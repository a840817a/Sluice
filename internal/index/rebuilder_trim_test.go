package index

import (
	"os"
	"slices"
	"testing"
)

// A rebuild of an index that Trims lets go everything below the lowest
// segment each representation holds, so that after a restart a DASH watcher
// does not take what an earlier trim removed for a gap (S2). Every other
// index leaves letGo alone, and none of them collects or evicts anything.
func TestRebuildSeedsLetGoBelowTheLowestHeld(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ret       Retention
		onDisk    []uint64
		trimmed   []uint64 // files removed by an earlier run, their sidecar records left
		wantHeld  []uint64
		wantLetGo uint64
	}{
		{"trimmed", trimsRetention(), span(1, 10), span(1, 4), span(5, 10), 4},
		{"never trimmed, numbering starts high", trimsRetention(), span(1000, 1010), nil, span(1000, 1010), 999},
		{"a gap above the lowest is no business of letGo", trimsRetention(), without(span(1, 10), 4, 5), span(1, 2), []uint64{3, 6, 7, 8, 9, 10}, 2},
		{"numbered from zero", trimsRetention(), span(0, 5), nil, span(0, 5), 0},
		{"unbounded index leaves letGo", Retention{}, span(1, 10), span(1, 4), span(5, 10), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeSurplusRep(t, dir, tc.onDisk, nil)
			for _, n := range tc.trimmed {
				if err := os.Remove(segPath(dir, n)); err != nil {
					t.Fatal(err)
				}
			}
			ci := NewChannelIndex(PublishImmediately, tc.ret)
			if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
				t.Fatal(err)
			}
			rep := ci.FindRep("0", "0", "v0")
			if got := segNos(rep.Held()); !slices.Equal(got, tc.wantHeld) {
				t.Errorf("held %v, want %v", got, tc.wantHeld)
			}
			if got := rep.LetGo(); got != tc.wantLetGo {
				t.Errorf("letGo = %d, want %d", got, tc.wantLetGo)
			}
			// A rebuild trims nothing, and a Trims index reports no file for
			// deletion at the next commit.
			if got := commitNext(ci, dir, tc.wantHeld[len(tc.wantHeld)-1]+1); got != nil {
				t.Errorf("the commit after the rebuild reports %v for deletion", got)
			}
			if got := len(ci.FindRep("0", "0", "v0").Held()); got != len(tc.wantHeld)+1 {
				t.Errorf("holds %d segments after one more, want %d", got, len(tc.wantHeld)+1)
			}
		})
	}
}

// A Trims index rebuilt with more than a ring's worth of segments holds all
// of them and collects none: only the window mode collects at rebuild.
func TestRebuildOfATrimsIndexCollectsNothing(t *testing.T) {
	dir := t.TempDir()
	n := uint64(LiveRingCapacity) + 80
	writeSurplusRep(t, dir, span(1000, 999+n), []uint64{5})
	ci := NewChannelIndex(PublishImmediately, trimsRetention())
	if err := RebuildFromDisk(ci, dir, "ch"); err != nil {
		t.Fatal(err)
	}
	if got := len(ci.FindRep("0", "0", "v0").Held()); got != int(n) {
		t.Errorf("holds %d segments, want all %d", got, n)
	}
	if got := commitNext(ci, dir, 999+n+1); got != nil {
		t.Errorf("the next commit reports %v for deletion", got)
	}
	if _, err := os.Stat(segPath(dir, 5)); err != nil {
		t.Errorf("the file below the range was deleted: %v", err)
	}
}
