package index

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// The window's arithmetic, with no index involved: given a live edge, where
// the window ends and starts, and how much media time it spans.
func TestWindow(t *testing.T) {
	tests := []struct {
		name         string
		w            Window
		liveEdge     float64
		wantSafeEdge float64
		wantStart    float64
		wantSpan     time.Duration
	}{
		{
			name:     "live edge behind the window",
			w:        Window{Depth: 12 * time.Second, SafeEdge: 3 * time.Second},
			liveEdge: 30, wantSafeEdge: 27, wantStart: 15, wantSpan: 15 * time.Second,
		},
		{
			name:     "safe edge widens the window",
			w:        Window{Depth: 12 * time.Second, SafeEdge: 10 * time.Second},
			liveEdge: 30, wantSafeEdge: 20, wantStart: 8, wantSpan: 22 * time.Second,
		},
		{
			name:     "no safe edge",
			w:        Window{Depth: 12 * time.Second},
			liveEdge: 30, wantSafeEdge: 30, wantStart: 18, wantSpan: 12 * time.Second,
		},
		{
			// A negative safe edge does not push the window past the live edge.
			name:     "negative safe edge is ignored",
			w:        Window{Depth: 12 * time.Second, SafeEdge: -3 * time.Second},
			liveEdge: 30, wantSafeEdge: 30, wantStart: 18, wantSpan: 9 * time.Second,
		},
		{
			name:     "no window configured",
			w:        Window{SafeEdge: 3 * time.Second},
			liveEdge: 30, wantSafeEdge: 27, wantStart: 27, wantSpan: 3 * time.Second,
		},
		{
			// Nothing published yet: the start lands in negative time.
			name:     "no live edge yet",
			w:        Window{Depth: 12 * time.Second, SafeEdge: 3 * time.Second},
			liveEdge: 0, wantSafeEdge: -3, wantStart: -15, wantSpan: 15 * time.Second,
		},
		{
			name:     "window longer than the stream so far",
			w:        Window{Depth: 60 * time.Second, SafeEdge: 3 * time.Second},
			liveEdge: 30, wantSafeEdge: 27, wantStart: -33, wantSpan: 63 * time.Second,
		},
		{
			name:     "start exactly at zero",
			w:        Window{Depth: 30 * time.Second},
			liveEdge: 30, wantSafeEdge: 30, wantStart: 0, wantSpan: 30 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.w.SafeEdgeSec(tc.liveEdge); got != tc.wantSafeEdge {
				t.Errorf("SafeEdgeSec(%v) = %v, want %v", tc.liveEdge, got, tc.wantSafeEdge)
			}
			if got := tc.w.StartSec(tc.liveEdge); got != tc.wantStart {
				t.Errorf("StartSec(%v) = %v, want %v", tc.liveEdge, got, tc.wantStart)
			}
			if got := tc.w.Span(); got != tc.wantSpan {
				t.Errorf("Span() = %v, want %v", got, tc.wantSpan)
			}
		})
	}
}

// What Commit expires and reports for deletion under a retention. Every
// segment is 2s long, segment n spans [2n, 2n+2), and its path is
// "<period>/<n>".
func TestCommitRetention(t *testing.T) {
	type commit struct {
		period string
		n      uint64
	}
	run := func(period string, from, to uint64) []commit {
		var out []commit
		for n := from; n <= to; n++ {
			out = append(out, commit{period, n})
		}
		return out
	}
	deleting := func(depth time.Duration) Retention {
		return Retention{Bounded: true, Window: Window{Depth: depth}, DeleteExpired: true}
	}
	tests := []struct {
		name      string
		retention Retention
		// barrier publishes under PublishAVBarrier and holds every segment
		// there with an empty audio AdaptationSet.
		barrier bool
		ringCap int
		commits []commit
		// wantRemoved is every path the commits reported, in order.
		wantRemoved []string
		wantExpired map[string]int
	}{
		{
			// Live edge 12s, 4s window: what ends before 8s has left.
			name:        "a period ages out what fell behind its window",
			retention:   deleting(4 * time.Second),
			commits:     run("A", 0, 5),
			wantRemoved: []string{"A/0", "A/1", "A/2"},
			wantExpired: map[string]int{"A": 3},
		},
		{
			// A advanced the channel 4s; B's advance of 4s more is a window.
			name:        "a period that stopped receiving segments ages out whole",
			retention:   deleting(4 * time.Second),
			commits:     append(run("A", 0, 2), run("B", 0, 7)...),
			wantRemoved: []string{"A/0", "A/1", "A/2", "B/0", "B/1", "B/2", "B/3", "B/4"},
			wantExpired: map[string]int{"A": 3, "B": 5},
		},
		{
			// A's segments wait on its empty audio AdaptationSet; B has none.
			name:        "a stopped period's unpublished segments age out with it",
			retention:   deleting(4 * time.Second),
			barrier:     true,
			commits:     append(run("A", 0, 2), run("B", 0, 7)...),
			wantRemoved: []string{"A/0", "A/1", "A/2", "B/0", "B/1", "B/2", "B/3", "B/4"},
			wantExpired: map[string]int{"A": 3, "B": 5},
		},
		{
			name:        "a stopped period stays until the channel advances a window",
			retention:   deleting(4 * time.Second),
			commits:     append(run("A", 0, 2), run("B", 0, 1)...),
			wantExpired: map[string]int{"A": 0, "B": 0},
		},
		{
			name:        "the ring reports a published segment it evicted",
			retention:   deleting(time.Hour),
			ringCap:     3,
			commits:     run("A", 0, 3),
			wantRemoved: []string{"A/0"},
			wantExpired: map[string]int{"A": 0},
		},
		{
			name:        "the ring reports a committed segment it evicted",
			retention:   deleting(time.Hour),
			barrier:     true,
			ringCap:     3,
			commits:     run("A", 0, 3),
			wantRemoved: []string{"A/0"},
			wantExpired: map[string]int{"A": 0},
		},
		{
			// 0 expires at the third commit, before the ring evicts it at
			// the fourth.
			name:        "an expired segment the ring evicts is not reported again",
			retention:   deleting(2 * time.Second),
			ringCap:     3,
			commits:     run("A", 0, 3),
			wantRemoved: []string{"A/0", "A/1"},
			wantExpired: map[string]int{"A": 1},
		},
		{
			name:        "without DeleteExpired segments expire but no path is reported",
			retention:   Retention{Bounded: true, Window: Window{Depth: 4 * time.Second}},
			commits:     append(run("A", 0, 2), run("B", 0, 7)...),
			wantExpired: map[string]int{"A": 3, "B": 5},
		},
		{
			name:        "the zero retention never expires",
			commits:     append(run("A", 0, 2), run("B", 0, 7)...),
			wantExpired: map[string]int{"A": 0, "B": 0},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := PublishImmediately
			if tc.barrier {
				policy = PublishAVBarrier
			}
			ci := NewChannelIndex(policy, tc.retention)
			if tc.ringCap > 0 {
				ci.ringCap = tc.ringCap
			}
			if tc.barrier {
				ci.Period("A").AS("1").SetMediaType(MediaAudio)
			}
			var removed []string
			for _, c := range tc.commits {
				res := ci.Commit(RepRef{PeriodID: c.period, ASID: "0", RepID: "v", MediaType: MediaVideo}, SegmentState{
					SegNo: c.n, StartPTS: int64(2 * c.n), EndPTS: int64(2*c.n + 2), Timescale: 1,
					Path: fmt.Sprintf("%s/%d", c.period, c.n),
				})
				removed = append(removed, res.Removed...)
			}
			if !slices.Equal(removed, tc.wantRemoved) {
				t.Errorf("removed %v, want %v", removed, tc.wantRemoved)
			}
			for period, want := range tc.wantExpired {
				if _, _, got := ci.FindRep(period, "0", "v").StatusCounts(); got != want {
					t.Errorf("period %s expired = %d, want %d", period, got, want)
				}
			}
		})
	}
}

// LetGo answers which numbers a representation has let go on purpose, pushed
// out of a full ring or aged out of the window, as opposed to never held: a
// watcher must not fetch the first kind back.
func TestLetGo(t *testing.T) {
	ref := RepRef{PeriodID: "p", ASID: "0", RepID: "v", MediaType: MediaVideo}
	tests := []struct {
		name      string
		retention Retention
		// last is the last of the segments 1..last committed in order,
		// segment n spanning [2n, 2n+2) s.
		last uint64
		want uint64
	}{
		{
			// 125 commits into a ring of liveRingCapacity push out 1..5.
			name:      "a full ring lets go what it pushes out",
			retention: Retention{Bounded: true},
			last:      125,
			want:      5,
		},
		{
			// Live edge 14 s, 4 s window: 1..3 end before 10 s.
			name:      "the window lets go what ages out",
			retention: Retention{Bounded: true, Window: Window{Depth: 4 * time.Second}},
			last:      6,
			want:      3,
		},
		{
			name:      "a ring that is not full lets nothing go",
			retention: Retention{Bounded: true},
			last:      liveRingCapacity,
			want:      0,
		},
		{
			name: "an unbounded index lets nothing go",
			last: 125,
			want: 0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ci := NewChannelIndex(PublishImmediately, tc.retention)
			for n := uint64(1); n <= tc.last; n++ {
				ci.Commit(ref, SegmentState{SegNo: n, StartPTS: int64(2 * n), EndPTS: int64(2*n + 2), Timescale: 1})
			}
			rep := ci.FindRep("p", "0", "v")
			if got := rep.LetGo(); got != tc.want {
				t.Errorf("LetGo = %d, want %d", got, tc.want)
			}
			// Everything above the mark is still held, and nothing at or
			// below it is held unexpired.
			held := map[uint64]SegmentStatus{}
			for _, s := range rep.Held() {
				held[s.SegNo] = s.Status
			}
			for n := uint64(1); n <= tc.last; n++ {
				status, ok := held[n]
				switch {
				case n > tc.want && !ok:
					t.Errorf("segment %d above LetGo %d is not held", n, tc.want)
				case n <= tc.want && ok && status != StatusExpired:
					t.Errorf("segment %d at or below LetGo %d is held unexpired", n, tc.want)
				}
			}
		})
	}
}
