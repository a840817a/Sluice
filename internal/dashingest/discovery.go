// Package dashingest polls a channel's DASH origin: it watches the MPD and
// turns what it advertises into segment download tasks.
//
// It is the DASH counterpart of internal/hlsingest. Everything downstream of
// the queue — fetching, validating, storing, indexing, publishing — is shared
// with HLS and lives in internal/pipeline, so this package holds only what is
// specific to reading a DASH manifest.
package dashingest

import (
	"math"
	"time"

	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// DiscoverTasks extracts all segment fetch tasks from a parsed MPD.
//
// Supports SegmentTemplate (number-based and SegmentTimeline) and SegmentList.
// SegmentBase representations are handled separately in Watcher.discoverSegmentBaseTasks.
//
// For static MPDs every segment from startNumber to lastSegNo is returned.
// For dynamic MPDs, callers pass both the last scheduled high-water mark and the
// on-disk segment set. This allows startup recovery to fetch:
//   - new segments with segNo > lastKnown[repKey]
//   - gaps still inside the current MPD window but missing on disk below the
//     current on-disk high-water mark
//
// mpdURL is where the MPD was fetched from; its BaseURLs resolve against it.
// channelID identifies the channel these tasks belong to.
// now places a dynamic MPD's live window and the tasks' deadline.
// lastKnown maps repKey → last enqueued segNo (pass nil for first call or static).
// presentMax maps repKey → highest segment number already present on disk.
// knownSegs maps repKey → set of segment numbers already present on disk.
//
// The second result reports that at least one representation's enumeration was
// truncated at mpd's per-representation cap, making len(tasks) a floor rather than the true
// segment count. Callers deriving a progress total from it must not present a
// percentage or an ETA, both of which would be wrong in the reassuring direction.
//
// The third result holds, for every AdaptationSet, the inits of the
// representations these addressing schemes locate, whether or not they have
// a task this pass. The returned tasks carry only those in ASInits; a caller
// that also discovers SegmentBase representations merges the two
// (shareASInits), since an AdaptationSet may mix them.
func DiscoverTasks(
	p *imdp.ParsedMPD,
	mpdURL string,
	channelID string,
	now time.Time,
	lastKnown map[string]uint64,
	presentMax map[string]uint64,
	knownSegs map[string]map[uint64]struct{},
) ([]*queue.SegmentTask, bool, InitLists) {
	if lastKnown == nil {
		lastKnown = make(map[string]uint64)
	}
	if presentMax == nil {
		presentMax = make(map[string]uint64)
	}
	if knownSegs == nil {
		knownSegs = make(map[string]map[uint64]struct{})
	}

	var tasks []*queue.SegmentTask
	// truncated is OR'd across every representation: the cap applies per rep, so
	// a multi-rep manifest can legitimately exceed it in total while each rep
	// stays under, and any single truncated rep makes the whole count a floor.
	truncated := false
	// liveEdge / startEdge bracket the segment numbers found across all reps.
	// Both are used to compute download priority (oldest segment first).
	liveEdge := uint64(0)
	startEdge := uint64(math.MaxUint64)

	// First pass: collect all (rep, segNo) pairs and find live edge.
	type entry struct {
		periodID   string
		asID       string
		repID      string
		mediaType  string
		initURL    string
		segNo      uint64
		url        string
		duration   uint64
		timescale  uint32
		rangeStart uint64
		rangeEnd   uint64 // 0 = full download
		// init byte range (SegmentList with <Initialization range="...">)
		initRangeStart uint64
		initRangeEnd   uint64
		// fallback URLs derived from alternative <BaseURL> elements
		fallbackURLs []string
		// asInits locates every init of the entry's AdaptationSet.
		asInits []queue.InitRef
	}
	var entries []entry
	inits := InitLists{}

	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			// Every entry of this AdaptationSet gets the init of every one of
			// its representations, including those with no entry this pass.
			asStart := len(entries)
			var asInits []queue.InitRef

			for _, rep := range as.Representations {
				a := p.Addressing(mpdURL, period, as, rep)
				if s := a.Scheme(); s != imdp.SchemeTemplate && s != imdp.SchemeList {
					continue // SegmentBase handled separately in watcher
				}
				repKey := repKey(channelID, period.ID, as.ID, rep.ID)

				init, hasInit := a.Init()
				if hasInit {
					asInits = append(asInits, queue.InitRef{
						RepID: rep.ID, InitURL: init.URL, InitRangeStart: init.Range.Start, InitRangeEnd: init.Range.End,
					})
				}

				segs, segsTruncated := a.Segments(now)
				truncated = truncated || segsTruncated
				for _, seg := range segs {
					if p.Type == imdp.PresentationDynamic &&
						!shouldFetchDynamicSegment(repKey, seg.Number, lastKnown, presentMax, knownSegs) {
						continue
					}
					if seg.Number > liveEdge {
						liveEdge = seg.Number
					}
					if seg.Number < startEdge {
						startEdge = seg.Number
					}
					entries = append(entries, entry{
						periodID:       period.ID,
						asID:           as.ID,
						repID:          rep.ID,
						mediaType:      string(as.MediaType),
						initURL:        init.URL,
						segNo:          seg.Number,
						url:            seg.Media.URL,
						duration:       seg.Duration,
						timescale:      seg.Timescale,
						rangeStart:     seg.Media.Range.Start,
						rangeEnd:       seg.Media.Range.End,
						initRangeStart: init.Range.Start,
						initRangeEnd:   init.Range.End,
						fallbackURLs:   seg.Media.Fallbacks,
					})
				}
			}
			for i := asStart; i < len(entries); i++ {
				entries[i].asInits = asInits
			}
			if len(asInits) > 0 {
				inits[ASRef{PeriodID: period.ID, ASID: as.ID}] = asInits
			}
		}
	}

	// Second pass: build tasks with priority relative to the oldest segment.
	// Priority 0 = oldest/first segment (fetched first); higher = newer.
	// Fetching oldest first ensures:
	//   - Static VOD: segments published in order → progressive preview from segment 1.
	//   - Dynamic live: oldest at-risk segments captured before CDN expiry;
	//     live-edge segments are freshest and tolerate being fetched slightly later.
	if startEdge == math.MaxUint64 {
		startEdge = 0 // no entries; safe default
	}
	deadline := liveDeadline(p, now)
	for _, e := range entries {
		priority := 0
		if e.segNo > startEdge {
			priority = int(e.segNo - startEdge)
		}
		tasks = append(tasks, &queue.SegmentTask{
			ChannelID:      channelID,
			PeriodID:       e.periodID,
			ASID:           e.asID,
			RepID:          e.repID,
			MediaType:      e.mediaType,
			SegNo:          e.segNo,
			URL:            e.url,
			RangeStart:     e.rangeStart,
			RangeEnd:       e.rangeEnd,
			InitURL:        e.initURL,
			InitRangeStart: e.initRangeStart,
			InitRangeEnd:   e.initRangeEnd,
			FallbackURLs:   e.fallbackURLs,
			Priority:       priority,
			Deadline:       deadline,
			Duration:       e.duration,
			Timescale:      e.timescale,
			DASHFields:     queue.DASHFields{ASInits: e.asInits},
		})
	}

	return tasks, truncated, inits
}

// ASRef names an AdaptationSet of a parsed MPD.
type ASRef struct{ PeriodID, ASID string }

// InitLists maps an AdaptationSet to the inits of those of its
// representations one discovery path locates, in the MPD's order.
type InitLists map[ASRef][]queue.InitRef

// shareASInits gives every task the init of each representation of its
// AdaptationSet that any of lists locates, in p's representation order.
// SegmentTemplate/SegmentList and SegmentBase representations are discovered
// separately, and one AdaptationSet may mix them: deciding it from either
// half alone could decrypt it while the other half has no key.
func shareASInits(p *imdp.ParsedMPD, tasks []*queue.SegmentTask, lists ...InitLists) {
	merged := make(map[ASRef][]queue.InitRef)
	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			ref := ASRef{PeriodID: period.ID, ASID: as.ID}
			var all []queue.InitRef
			for _, rep := range as.Representations {
			find:
				for _, l := range lists {
					for _, init := range l[ref] {
						if init.RepID == rep.ID {
							all = append(all, init)
							break find
						}
					}
				}
			}
			merged[ref] = all
		}
	}
	for _, t := range tasks {
		t.ASInits = merged[ASRef{PeriodID: t.PeriodID, ASID: t.ASID}]
	}
}

func shouldFetchDynamicSegment(
	repKey string,
	segNo uint64,
	lastKnown map[string]uint64,
	presentMax map[string]uint64,
	knownSegs map[string]map[uint64]struct{},
) bool {
	if segNo > lastKnown[repKey] {
		return true
	}

	// Only treat lower segment numbers as restart gaps when they are below the
	// current on-disk high-water mark. This avoids re-enqueueing freshly
	// discovered segments that are still downloading.
	maxPresent := presentMax[repKey]
	if maxPresent == 0 || segNo > maxPresent {
		return false
	}

	segSet := knownSegs[repKey]
	if len(segSet) == 0 {
		return false
	}
	_, ok := segSet[segNo]
	return !ok
}

// liveDeadline returns the absolute deadline after which segments listed at
// now are stale. For static MPDs it returns zero (no deadline).
func liveDeadline(p *imdp.ParsedMPD, now time.Time) time.Time {
	if p.Type != imdp.PresentationDynamic {
		return time.Time{}
	}
	if p.TimeShiftBufferDepth > 0 {
		return now.Add(p.TimeShiftBufferDepth)
	}
	// Fallback: 30 seconds
	return now.Add(30 * time.Second)
}

// repKey delegates to queue.RepKey so this package's lastKnown/presentMax maps
// and the processor's per-representation maps cannot drift apart on formatting.
func repKey(channelID, periodID, asID, repID string) string {
	return queue.RepKey(channelID, periodID, asID, repID)
}
