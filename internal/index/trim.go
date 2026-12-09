package index

import "math"

// TrimRep removes the segments of ref's representation numbered at or below
// throughSegNo from an index that Trims, and returns the paths of the files
// of the segments it removed, for the caller to delete once this has
// returned: the index stops publishing a segment before its file goes.
//
// Only a prefix can go, so a trim never opens a hole: asking for a number
// in the middle removes everything up to it. Numbers the representation does
// not hold are not touched, and nothing is removed for a number above the
// representation's newest that it never held. The removed numbers, ones with
// no timing included, are let go (LetGo), so a DASH watcher does not fetch
// them back. The representation stays in the index when it is left empty, and
// the lifetime ranges and discontinuities its playlists are numbered by
// (SegNoRange, Discontinuities) never shrink.
//
// It also records, per period, where the retained history now starts
// (RetainedSince): the earliest start, over the period's representations, of
// the first timed segment each still holds, so that tracks which disagree keep
// more of whatever is recorded by media time; +Inf once every representation
// of the period is empty.
//
// On an index that does not Trim, or for a representation it does not know,
// it does nothing and returns nil. The caller is the only goroutine that
// commits to the index while it runs: it is the channel's processor.
func (ci *ChannelIndex) TrimRep(ref RepRef, throughSegNo uint64) []string {
	if !ci.retention.Trims || ci.retention.Bounded {
		return nil
	}
	ci.retainMu.Lock()
	defer ci.retainMu.Unlock()

	rep := ci.FindRep(ref.PeriodID, ref.ASID, ref.RepID)
	if rep == nil {
		return nil
	}
	removed := rep.removeThrough(throughSegNo)
	var paths []string
	for _, s := range removed {
		if s.Path != "" {
			paths = append(paths, s.Path)
		}
	}
	if len(removed) == 0 {
		return nil
	}

	ci.mu.RLock()
	ps := ci.periods[ref.PeriodID]
	ci.mu.RUnlock()
	ps.recordTrim()
	return paths
}

// removeThrough removes the segments numbered at or below segNo, lets their
// numbers go, and returns them.
func (rs *RepresentationState) removeThrough(segNo uint64) []SegmentState {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	removed := rs.buf.Remove(segNo)
	for _, s := range removed {
		rs.letGo = max(rs.letGo, s.SegNo)
	}
	return removed
}

// firstTimed returns the start, in seconds, of the lowest-numbered segment
// the representation holds that has timing, whether it found one, and
// whether the representation holds any segment at all.
func (rs *RepresentationState) firstTimed() (startSec float64, timed, nonEmpty bool) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	var lowest uint64
	for _, s := range rs.buf.Snapshot() {
		nonEmpty = true
		if s.Timescale == 0 || (timed && s.SegNo >= lowest) {
			continue
		}
		lowest, startSec, timed = s.SegNo, s.StartSec(), true
	}
	return startSec, timed, nonEmpty
}

// recordTrim recomputes where the period's retained history starts after a
// representation of it was trimmed. It never moves back: what a trim let go
// stays gone. Caller holds retainMu.
func (ps *PeriodState) recordTrim() {
	since, anyKept, anyTimed := math.Inf(1), false, false
	ps.ForEachRep(func(_, _ string, rep *RepresentationState) {
		sec, timed, nonEmpty := rep.firstTimed()
		anyKept = anyKept || nonEmpty
		if timed {
			anyTimed = true
			since = min(since, sec)
		}
	})
	switch {
	case !anyKept:
		since = math.Inf(1)
	case !anyTimed:
		// Segments are held but none says where the history starts.
		return
	}
	ps.trimSec = max(ps.trimSec, since)
	ps.trimmed = true
}

// trimmedSince is RetainedSince for an index that Trims: where the period's
// history starts after TrimRep, 0 for a period nothing was trimmed from, and
// false for a period the index does not know.
func (ci *ChannelIndex) trimmedSince(id string) (float64, bool) {
	ci.mu.RLock()
	ps, ok := ci.periods[id]
	ci.mu.RUnlock()
	if !ok {
		return 0, false
	}
	ci.retainMu.Lock()
	defer ci.retainMu.Unlock()
	if !ps.trimmed {
		return 0, true
	}
	return ps.trimSec, true
}
