package index

import (
	"math"
	"testing"
	"time"
)

// RetainedSince says, by media time, what retain lets a period's segments
// go before: its window's start at its live edge, or everything once the
// period aged out whole; nothing for an unbounded index or a period with
// no edge.
func TestRetainedSince(t *testing.T) {
	ci := NewChannelIndex(PublishImmediately, Retention{Bounded: true, Window: Window{Depth: 4 * time.Second}, DeleteExpired: true})
	commit := func(period string, n uint64) {
		ci.Commit(RepRef{PeriodID: period, ASID: "0", RepID: "v", MediaType: MediaVideo},
			SegmentState{SegNo: n, StartPTS: int64(2 * n), EndPTS: int64(2*n + 2), Timescale: 1})
	}
	if _, ok := ci.RetainedSince("A"); ok {
		t.Error("an unknown period has a retention point")
	}
	for n := uint64(0); n <= 5; n++ {
		commit("A", n)
	}
	// Live edge 12 s, 4 s window.
	if sec, ok := ci.RetainedSince("A"); !ok || sec != 8 {
		t.Errorf("A: RetainedSince = %v, %v; want 8, true", sec, ok)
	}
	for n := uint64(0); n <= 7; n++ {
		commit("B", n)
	}
	if sec, ok := ci.RetainedSince("A"); !ok || !math.IsInf(sec, 1) {
		t.Errorf("A once aged out whole: RetainedSince = %v, %v; want +Inf, true", sec, ok)
	}
	if sec, ok := ci.RetainedSince("B"); !ok || sec != 12 {
		t.Errorf("B: RetainedSince = %v, %v; want 12, true", sec, ok)
	}

	unbounded := NewChannelIndex(PublishImmediately, Retention{})
	unbounded.Commit(RepRef{PeriodID: "A", ASID: "0", RepID: "v", MediaType: MediaVideo},
		SegmentState{SegNo: 1, StartPTS: 2, EndPTS: 4, Timescale: 1})
	if _, ok := unbounded.RetainedSince("A"); ok {
		t.Error("an unbounded index has a retention point")
	}
}
