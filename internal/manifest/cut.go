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
// In the period the presentation is cut in, a Representation's run also ends
// where its time goes back (risingRun): a cut at one time leaves a run only
// if time rises with the number. Every timed audio or video Representation
// there that its own run shortens, by a hole or by a rewind, sets that time;
// one it does not shorten, and text, never move it. Text is cut to its own
// run and clipped to that time. Which period is cut in is decided by holes in
// the numbers alone, so a period without one lists what the index holds, even
// where its time goes back.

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
// origin description names. A Representation whose numbers skip none lists
// what the index holds, as projected on to the live window, unless a hole in
// timed audio or video cuts its period or drops it.
type servedRun struct {
	snap  index.Snapshot
	lists map[repKey]servedList
	// dropped are the periods the run leaves out whole, because it ends before
	// them (a VOD) or starts after them (live).
	dropped map[string]bool
	// cut are the periods the run cuts at a time: the one in which timed
	// audio or video has a hole in its numbers. A Representation of such a
	// period that the cut empties is left out, and is not announced from the
	// origin's template either.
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

	// The period the presentation is cut in, decided by holes in the numbers
	// of timed audio and video alone: one run for the whole presentation, so
	// a VOD ends at its first hole and live starts at its newest.
	holed := -1
	for i := range orig.Periods {
		for _, m := range members[i] {
			segs := run.lists[m.key].segs
			if !m.text && hasHole(segs) && timed(segs) {
				if holed < 0 || !fromOldest {
					holed = i
				}
				break
			}
		}
	}

	// The time that period is cut at, from every timed audio and video
	// Representation whose list its own run shortens, by a hole or by a
	// rewind: where the shortest oldest run ends, or where the latest newest
	// run starts. A Representation that is not shortened does not move it, or
	// one that joined late would.
	var cutAt float64
	runs := make(map[repKey][]index.SegmentState)
	if holed >= 0 {
		found := false
		for _, m := range members[holed] {
			segs := run.lists[m.key].segs
			if m.text || len(segs) == 0 || !timed(segs) {
				continue
			}
			whole := index.ContiguousRun(segs, fromOldest)
			r := risingRun(whole, fromOldest)
			runs[m.key] = r
			if len(r) == len(whole) && !hasHole(segs) {
				continue
			}
			at := r[0].StartSec()
			if fromOldest {
				at = r[len(r)-1].EndSec()
			}
			if !found || (fromOldest && at < cutAt) || (!fromOldest && at > cutAt) {
				cutAt, found = at, true
			}
		}
	}

	for i, period := range orig.Periods {
		if holed >= 0 && (fromOldest && i > holed || !fromOldest && i < holed) {
			run.dropped[period.ID] = true
			continue
		}
		for _, m := range members[i] {
			list := run.lists[m.key]
			// In the cut period, timed audio and video keep their rising run.
			// Anything else with a hole (text, an untimed Representation, in
			// any period) keeps its own run of numbers.
			if r, ok := runs[m.key]; i == holed && ok {
				list.segs = r
			} else if hasHole(list.segs) {
				list.segs = index.ContiguousRun(list.segs, fromOldest)
			}
			if i == holed {
				list.segs = clipToCut(list.segs, cutAt, fromOldest)
				run.cut[period.ID] = true
			}
			run.lists[m.key] = list
		}
	}
	return run
}

// timed reports whether every segment of segs says where it lies in time:
// one with no timescale or no end says nothing of where to cut.
func timed(segs []index.SegmentState) bool {
	for _, s := range segs {
		if s.Timescale == 0 || s.EndPTS == 0 {
			return false
		}
	}
	return true
}

// risingRun shortens segs, a run of consecutive numbers, to the part in
// which time does not go back: the longest prefix whose start times do not
// fall for the oldest run, the longest such suffix for the newest. A source
// whose timestamps rewind inside one period (an HLS discontinuity keeps the
// period) gives a rewind that ends a run as a hole does, so that, in the
// period a cut is made in, time rises with the number all through what is
// listed and a cut at one time leaves each Representation a run.
func risingRun(segs []index.SegmentState, fromOldest bool) []index.SegmentState {
	if fromOldest {
		n := 1
		for n < len(segs) && segs[n].StartPTS >= segs[n-1].StartPTS {
			n++
		}
		return segs[:n]
	}
	n := len(segs) - 1
	for n > 0 && segs[n].StartPTS >= segs[n-1].StartPTS {
		n--
	}
	return segs[n:]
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
