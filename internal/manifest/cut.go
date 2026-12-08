package manifest

import (
	"slices"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// A DASH client numbers the segments of a $Number$ SegmentTemplate by
// position: the nth entry of the SegmentTimeline is segment startNumber+n-1.
// Segments stored under numbers that skip (1,2,3,7,8,9) would be asked for
// under numbers the gateway never stored, so the manifest lists one run of
// consecutive numbers, as the HLS playlists do (index.ContiguousRun): the
// oldest run for a VOD and for the static modes, whose history is meant to be
// complete, and the newest for live, which follows the live edge past a
// segment that is lost for good. A gap in time between consecutive numbers is
// no hole: the timeline starts a new entry there and the numbering still holds.
//
// The audio and video of a presentation are one stream, so the run is cut at
// one media time for all of them (and across periods, for one run in all).
// Text is cut to its own run and clipped to that time, and never moves it.

// repKey is one Representation of the index.
type repKey struct {
	periodID, asID, repID string
}

// servedList is what the manifest lists of one Representation.
type servedList struct {
	segs []index.SegmentState
	// anchorPTS is the start of the first segment the Representation had
	// before it was cut. presentationTimeOffset follows it, never the cut: a
	// live cut starts each Representation at a different segment, and an
	// offset that moved with it would put audio and video out of step.
	anchorPTS int64
}

// servedRun is the segments a manifest lists, for every Representation its
// origin description names. With no hole in any audio or video Representation
// it is what the index holds, as projected on to the live window, and cuts
// nothing.
type servedRun struct {
	snap  index.Snapshot
	lists map[repKey]servedList
	// dropped are the periods the run leaves out whole, because it ends before
	// them (a VOD) or starts after them (live).
	dropped map[string]bool
	// cut are the periods the run cuts at a time: audio and video that have a
	// hole in them. A Representation of such a period that the cut empties is
	// left out, and is not announced from the origin's template either.
	cut map[string]bool
}

// serveRun decides which segments of snap the manifest of orig lists.
func serveRun(orig *imdp.ParsedMPD, snap index.Snapshot, cfg GeneratorConfig) servedRun {
	fromOldest := cfg.Mode != ModeLive
	run := servedRun{
		snap:    snap,
		lists:   make(map[repKey]servedList),
		dropped: make(map[string]bool),
		cut:     make(map[string]bool),
	}

	// What each Representation holds, before any cut: what the live window
	// shows of the index, or all of it.
	type member struct {
		key  repKey
		text bool
	}
	members := make([][]member, len(orig.Periods))
	for i, period := range orig.Periods {
		for _, as := range period.AdaptationSets {
			for _, rep := range as.Representations {
				key := repKey{period.ID, as.ID, rep.ID}
				segs := snap.Published(period.ID, as.ID, rep.ID)
				if cfg.Mode == ModeLive {
					segs = projectPublishedSegments(segs, cfg)
				}
				list := servedList{segs: segs}
				if len(segs) > 0 {
					list.anchorPTS = segs[0].StartPTS
				}
				run.lists[key] = list
				members[i] = append(members[i], member{key, as.MediaType == imdp.MediaText})
			}
		}
	}

	// The time each period would be cut at, from the audio and video
	// Representations that have a hole: where the shortest oldest run ends, or
	// where the latest newest run starts. A Representation without a hole does
	// not move it, or one that joined late would.
	cutAt := make([]float64, len(orig.Periods))
	holed := -1 // the period the presentation is cut in
	for i := range orig.Periods {
		found := false
		for _, m := range members[i] {
			segs := run.lists[m.key].segs
			if m.text || !hasHole(segs) {
				continue
			}
			r := index.ContiguousRun(segs, fromOldest)
			edge := r[0]
			if fromOldest {
				edge = r[len(r)-1]
			}
			// A segment with no timing says nothing of where to cut: that
			// Representation is cut to its own run alone.
			if edge.Timescale == 0 || edge.EndPTS == 0 {
				continue
			}
			at := edge.StartSec()
			if fromOldest {
				at = edge.EndSec()
			}
			if !found || (fromOldest && at < cutAt[i]) || (!fromOldest && at > cutAt[i]) {
				cutAt[i], found = at, true
			}
		}
		// One run for the whole presentation: a VOD ends at its first hole,
		// live starts at its newest.
		if found && (holed < 0 || !fromOldest) {
			holed = i
		}
	}

	for i, period := range orig.Periods {
		if holed >= 0 && (fromOldest && i > holed || !fromOldest && i < holed) {
			run.dropped[period.ID] = true
			continue
		}
		for _, m := range members[i] {
			list := run.lists[m.key]
			// A Representation with a hole keeps its own run, and the periods
			// that the run does not cut have no hole in audio or video.
			if hasHole(list.segs) {
				list.segs = index.ContiguousRun(list.segs, fromOldest)
			}
			if i == holed {
				at := cutAt[i]
				list.segs = clipToCut(list.segs, at, fromOldest)
				run.cut[period.ID] = true
			}
			run.lists[m.key] = list
		}
	}
	return run
}

// clipToCut trims segs, a run of consecutive numbers, at time at: the
// oldest run keeps the longest prefix of segments that start before it,
// the newest the longest suffix of segments that end after it. Trimming
// only at an end keeps a run a run, whatever order the times are in: a
// source whose timestamps rewind in one period would otherwise lose a
// segment from the middle and open a hole.
func clipToCut(segs []index.SegmentState, at float64, fromOldest bool) []index.SegmentState {
	if fromOldest {
		n := 0
		for n < len(segs) && segs[n].StartSec() < at {
			n++
		}
		return slices.Clone(segs[:n])
	}
	n := len(segs)
	for n > 0 && segs[n-1].EndSec() > at {
		n--
	}
	return slices.Clone(segs[n:])
}

// hasHole reports whether segs, sorted by number, skip one.
func hasHole(segs []index.SegmentState) bool {
	for i := 1; i < len(segs); i++ {
		if segs[i].SegNo > segs[i-1].SegNo+1 {
			return true
		}
	}
	return false
}

// forEachRep calls fn for every Representation of the snapshot with what the
// manifest lists of it: nothing of a dropped period, and nothing of a
// Representation the origin description does not name in a period the run cuts,
// where it would stretch what the cut ended. Elsewhere such a Representation
// is what the snapshot holds.
func (r servedRun) forEachRep(fn func(index.RepRef, []index.SegmentState)) {
	r.snap.ForEachRep(func(ref index.RepRef, published []index.SegmentState) {
		if r.dropped[ref.PeriodID] {
			return
		}
		if list, ok := r.lists[repKey{ref.PeriodID, ref.ASID, ref.RepID}]; ok {
			published = list.segs
		} else if r.cut[ref.PeriodID] {
			return
		}
		fn(ref, published)
	})
}
