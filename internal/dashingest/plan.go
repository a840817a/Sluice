package dashingest

import (
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// repHolding is what the gateway holds of one representation: the highest
// segment number it enqueued, and the segments it has stored.
type repHolding struct {
	enqueued  uint64
	storedMax uint64
	stored    map[uint64]struct{}
}

// holdings maps queue.RepKey to what the gateway holds of that
// representation.
type holdings map[string]repHolding

// top is the highest segment number the gateway has stored or enqueued for
// repKey.
func (h holdings) top(repKey string) uint64 {
	r := h[repKey]
	return max(r.storedMax, r.enqueued)
}

// wants reports whether a dynamic MPD that lists segNo of repKey should have
// it fetched: it is newer than anything enqueued, or it is a gap the index
// does not hold below the highest stored segment.
func (h holdings) wants(repKey string, segNo uint64) bool {
	r := h[repKey]
	if segNo > r.enqueued {
		return true
	}

	// Only treat lower segment numbers as restart gaps when they are below the
	// current on-disk high-water mark. This avoids re-enqueueing freshly
	// discovered segments that are still downloading.
	if r.storedMax == 0 || segNo > r.storedMax {
		return false
	}
	if len(r.stored) == 0 {
		return false
	}
	_, ok := r.stored[segNo]
	return !ok
}

// readHoldings reads what ci stores, and takes enqueued as the highest
// segment number enqueued per representation (nil for none).
func readHoldings(channelID string, ci *index.ChannelIndex, enqueued map[string]uint64) holdings {
	h := make(holdings)
	ci.ForEachRep(func(ref index.RepRef, rep *index.RepresentationState) {
		held := rep.Held()
		if len(held) == 0 || held[len(held)-1].SegNo == 0 {
			return
		}
		stored := make(map[uint64]struct{}, len(held))
		for _, s := range held {
			stored[s.SegNo] = struct{}{}
		}
		h[repKey(channelID, ref.PeriodID, ref.ASID, ref.RepID)] = repHolding{
			storedMax: held[len(held)-1].SegNo,
			stored:    stored,
		}
	})
	for k, n := range enqueued {
		r := h[k]
		r.enqueued = n
		h[k] = r
	}
	return h
}

// sidxFetch is one request pair a SegmentBase representation needs before it
// can be planned: its index, and its init when the MPD gives no range for it.
type sidxFetch struct {
	repKey    string
	index     imdp.Location
	init      imdp.Location
	probeInit bool
}

// sidxResult is what fetching one sidxFetch found.
type sidxResult struct {
	// init is the init's byte range: the MPD's, or the one probed for.
	init imdp.ByteRange
	// sidx holds the index bytes; empty when err is set.
	sidx []byte
	err  error
}

// segmentBaseFetches lists what p's SegmentBase representations need fetched.
// A representation with no addressable index is left out.
func segmentBaseFetches(p *imdp.ParsedMPD, mpdURL, channelID string) []sidxFetch {
	var fs []sidxFetch
	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			for _, rep := range as.Representations {
				a := p.Addressing(mpdURL, period, as, rep)
				if a.Scheme() != imdp.SchemeBase {
					continue
				}
				idx, ok := a.Index()
				if !ok {
					slog.Warn("SegmentBase rep has no addressable index, skipping",
						"channel", channelID, "rep", rep.ID)
					continue
				}
				init, _ := a.Init()
				fs = append(fs, sidxFetch{
					repKey:    repKey(channelID, period.ID, as.ID, rep.ID),
					index:     idx,
					init:      init,
					probeInit: init.Range == (imdp.ByteRange{}),
				})
			}
		}
	}
	return fs
}

// planInput is everything planMPD decides from.
type planInput struct {
	mpd       *imdp.ParsedMPD
	mpdURL    string
	channelID string
	// held filters a dynamic MPD's segments; nil keeps them all.
	held    holdings
	now     time.Time
	indexes map[string]sidxResult
}

// plan is what one MPD asks to be fetched.
type plan struct {
	// tasks are in presentation order (lowest Priority first).
	tasks []*queue.SegmentTask
	// total is the number of segments a static MPD names; zero for a dynamic
	// one, which has none.
	total uint64
	// capped reports that total is a floor: a representation's enumeration
	// was truncated at mpd's per-representation cap.
	capped bool
}

// planMPD decides which segment tasks in.mpd asks for, of every addressing
// scheme. It does no I/O: what a SegmentBase representation needs fetched is
// in in.indexes.
func planMPD(in planInput) plan {
	p := in.mpd
	tasks, truncated, listed := planListed(in)
	sbTasks, sbInits := planSegmentBase(in)
	tasks = append(tasks, sbTasks...)
	shareASInits(p, tasks, listed, sbInits)

	// The broker is fed in presentation order rather than one representation
	// at a time. Discovery walks period → AdaptationSet → Representation, so
	// its natural output is every segment of the first representation, then
	// the next — and while the whole asset fits in the queue that does not
	// matter, because the broker is a priority queue and pops by segment
	// number anyway.
	//
	// A bounded queue removes that safety net: what has not been pushed
	// cannot be chosen, so a representation-at-a-time feed leaves the queue
	// holding only the first representation while the rest of the asset
	// waits. Audio, discovered last, would not start until the video was
	// nearly done — and with no audio to align against, the A/V barrier
	// publishes nothing, so an ingest that is visibly progressing stays
	// unplayable until the end.
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].Priority < tasks[j].Priority })

	pl := plan{tasks: tasks}
	if p.Type == imdp.PresentationStatic {
		pl.total = uint64(len(tasks))
		pl.capped = truncated
	}
	return pl
}

// planSegmentBase returns one task per subsegment of the SegmentBase
// representations whose index in.indexes holds, and the init of every
// addressable SegmentBase representation by AdaptationSet, including one whose
// index could not be read (see planListed).
func planSegmentBase(in planInput) ([]*queue.SegmentTask, InitLists) {
	p := in.mpd
	var tasks []*queue.SegmentTask
	inits := InitLists{}
	deadline := liveDeadline(p, in.now)

	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			// As in planListed, every task of the AdaptationSet locates
			// the init of each of its representations.
			asStart := len(tasks)
			var asInits []queue.InitRef

			for _, rep := range as.Representations {
				a := p.Addressing(in.mpdURL, period, as, rep)
				if a.Scheme() != imdp.SchemeBase {
					continue
				}
				if _, ok := a.Index(); !ok {
					continue
				}

				init, _ := a.Init()
				rk := repKey(in.channelID, period.ID, as.ID, rep.ID)
				res, fetched := in.indexes[rk]
				if fetched {
					init.Range = res.init
				}

				// The init is listed even if the index below cannot be read:
				// the AdaptationSet is decided from every representation.
				asInits = append(asInits, queue.InitRef{
					RepID: rep.ID, InitURL: init.URL, InitRangeStart: init.Range.Start, InitRangeEnd: init.Range.End,
				})
				if !fetched || res.err != nil {
					continue
				}

				// Parse sidx to enumerate subsegments.
				segs, err := a.IndexedSegments(res.sidx)
				if err != nil {
					slog.Warn("SegmentBase sidx parse failed",
						"rep", rep.ID, "err", err)
					continue
				}

				for _, seg := range segs {
					segNo := seg.Number
					if p.Type == imdp.PresentationDynamic && in.held != nil &&
						!in.held.wants(rk, segNo) {
						continue
					}
					// Match SegmentTemplate/SegmentList scheduling: oldest
					// in-window segments are fetched first so they do not
					// disappear from the origin's DVR window.
					priority := int(segNo - 1)
					tasks = append(tasks, &queue.SegmentTask{
						ChannelID:      in.channelID,
						PeriodID:       period.ID,
						ASID:           as.ID,
						RepID:          rep.ID,
						MediaType:      string(as.MediaType),
						SegNo:          segNo,
						URL:            seg.Media.URL,
						RangeStart:     seg.Media.Range.Start,
						RangeEnd:       seg.Media.Range.End,
						InitURL:        init.URL,
						InitRangeStart: init.Range.Start,
						InitRangeEnd:   init.Range.End,
						FallbackURLs:   seg.Media.Fallbacks,
						Priority:       priority,
						Deadline:       deadline,
						Duration:       seg.Duration,
						Timescale:      seg.Timescale,
						DASHFields:     queue.DASHFields{Start: seg.Time},
					})
				}
			}
			for _, t := range tasks[asStart:] {
				t.ASInits = asInits
			}
			if len(asInits) > 0 {
				inits[ASRef{PeriodID: period.ID, ASID: as.ID}] = asInits
			}
		}
	}
	return tasks, inits
}

// planListed returns the tasks of the SegmentTemplate and SegmentList
// representations of in.mpd, whether any representation's enumeration was
// truncated at mpd's per-representation cap (making len(tasks) a floor rather
// than the true segment count), and the inits of the representations these
// schemes locate, by AdaptationSet, whether or not they have a task this
// pass. The tasks carry only those in ASInits; planMPD merges them with the
// SegmentBase ones (shareASInits), since an AdaptationSet may mix them.
//
// For a dynamic MPD in.held, when set, drops what the gateway has already
// enqueued, except a gap inside the current MPD window that is missing on
// disk below the on-disk high-water mark.
func planListed(in planInput) ([]*queue.SegmentTask, bool, InitLists) {
	p, mpdURL, channelID, now := in.mpd, in.mpdURL, in.channelID, in.now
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
		start      uint64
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

				timing := a.Timing()
				segs, segsTruncated := a.Segments(now)
				truncated = truncated || segsTruncated
				for _, seg := range segs {
					if p.Type == imdp.PresentationDynamic && in.held != nil &&
						!in.held.wants(repKey, seg.Number) {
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
						start:          segmentStart(timing, seg),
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
			DASHFields:     queue.DASHFields{ASInits: e.asInits, Start: e.start},
		})
	}

	return tasks, truncated, inits
}

// segmentStart is where timing places seg, in media time: by its number
// when the representation declares a segment duration, and otherwise by
// the time its SegmentTimeline or index gives it.
func segmentStart(timing imdp.Timing, seg imdp.Segment) uint64 {
	if timing.Duration > 0 && seg.Number >= timing.StartNumber {
		return timing.PresentationTimeOffset + (seg.Number-timing.StartNumber)*timing.Duration
	}
	return seg.Time
}
