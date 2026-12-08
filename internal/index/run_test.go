package index

import (
	"slices"
	"testing"
)

func TestContiguousRun(t *testing.T) {
	segs := func(nos ...uint64) []SegmentState {
		out := make([]SegmentState, len(nos))
		for i, n := range nos {
			out[i] = SegmentState{SegNo: n}
		}
		return out
	}
	numbers := func(in []SegmentState) []uint64 {
		var out []uint64
		for _, s := range in {
			out = append(out, s.SegNo)
		}
		return out
	}
	for _, tc := range []struct {
		name           string
		in             []SegmentState
		oldest, newest []uint64
	}{
		{"empty", nil, nil, nil},
		{"one segment", segs(5), []uint64{5}, []uint64{5}},
		{"no hole", segs(3, 4, 5), []uint64{3, 4, 5}, []uint64{3, 4, 5}},
		{"one hole", segs(1, 2, 3, 7, 8), []uint64{1, 2, 3}, []uint64{7, 8}},
		{"several holes", segs(1, 3, 4, 6, 7, 8), []uint64{1}, []uint64{6, 7, 8}},
		{"segment 2 missing", segs(1, 3, 4), []uint64{1}, []uint64{3, 4}},
		{"duplicates are not a hole", segs(5, 6, 7, 7, 8), []uint64{5, 6, 7, 8}, []uint64{5, 6, 7, 8}},
		{"unsorted input", segs(8, 1, 7, 3, 2), []uint64{1, 2, 3}, []uint64{7, 8}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := numbers(tc.in)
			for _, m := range []struct {
				name       string
				fromOldest bool
				want       []uint64
			}{{"oldest", true, tc.oldest}, {"newest", false, tc.newest}} {
				got := numbers(ContiguousRun(tc.in, m.fromOldest))
				if !slices.Equal(got, m.want) {
					t.Errorf("%s run = %v, want %v", m.name, got, m.want)
				}
			}
			if got := numbers(tc.in); !slices.Equal(got, before) {
				t.Errorf("input was reordered: %v, was %v", got, before)
			}
		})
	}

	t.Run("a repeated number keeps the later state", func(t *testing.T) {
		in := []SegmentState{{SegNo: 1, Path: "old"}, {SegNo: 1, Path: "new"}, {SegNo: 2}}
		if got := ContiguousRun(in, true); len(got) != 2 || got[0].Path != "new" {
			t.Errorf("run = %+v, want segment 1 as its later state, then 2", got)
		}
	})
}
