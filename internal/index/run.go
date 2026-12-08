package index

import "sort"

// ContiguousRun returns the longest run of consecutive segment numbers.
//
// With fromOldest the run is anchored at the oldest segment: the history is
// meant to be complete, so a hole means everything after it is untrustworthy
// and is cut. Otherwise the run is anchored at the newest segment, so that a
// permanently lost segment does not stall the output at the hole forever: the
// gateway keeps following the live edge.
//
// Only the numbers decide, never the times: segments whose numbers run on
// across a gap in time are one run.
func ContiguousRun(segs []SegmentState, fromOldest bool) []SegmentState {
	if len(segs) == 0 {
		return nil
	}

	sorted := make([]SegmentState, len(segs))
	copy(sorted, segs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].SegNo < sorted[j].SegNo })

	// A repeated segment number is not a break in coverage, but it fails the
	// "next == prev+1" test below and would truncate the playlist to a couple of
	// segments — a silent stall for every player. The index collapses duplicates
	// before they reach here; this keeps a regression in the index from turning
	// into an outage.
	uniq := sorted[:1]
	for _, s := range sorted[1:] {
		if s.SegNo == uniq[len(uniq)-1].SegNo {
			uniq[len(uniq)-1] = s // keep the later state
			continue
		}
		uniq = append(uniq, s)
	}
	sorted = uniq

	if fromOldest {
		end := 1
		for end < len(sorted) && sorted[end].SegNo == sorted[end-1].SegNo+1 {
			end++
		}
		return sorted[:end]
	}

	start := len(sorted) - 1
	for start > 0 && sorted[start].SegNo == sorted[start-1].SegNo+1 {
		start--
	}
	return sorted[start:]
}
