package index

import (
	"slices"
	"testing"
)

func ringNos(r *RingBuffer) []uint64 {
	var out []uint64
	for _, s := range r.Snapshot() {
		out = append(out, s.SegNo)
	}
	return out
}

func entryNos(ss []SegmentState) []uint64 {
	var out []uint64
	for _, s := range ss {
		out = append(out, s.SegNo)
	}
	return out
}

// Remove drops the entries numbered at or below a number from an unbounded
// ring, keeping the rest in order, and the position map must follow the new
// slots: a later push of a number the ring holds replaces it in place, and
// one it no longer holds is new.
func TestRingBufferRemove(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pushed      []uint64
		through     uint64
		wantKept    []uint64
		wantRemoved []uint64
	}{
		{"a prefix", []uint64{1, 2, 3, 4, 5, 6}, 3, []uint64{4, 5, 6}, []uint64{1, 2, 3}},
		{"nothing", []uint64{4, 5, 6}, 3, []uint64{4, 5, 6}, nil},
		{"nothing from an empty ring", nil, 9, nil, nil},
		{"everything", []uint64{1, 2, 3}, 3, nil, []uint64{1, 2, 3}},
		{"more than everything", []uint64{1, 2, 3}, 100, nil, []uint64{1, 2, 3}},
		{"a number in a gap removes up to it", []uint64{1, 2, 3, 6, 7}, 4, []uint64{6, 7}, []uint64{1, 2, 3}},
		{"insertion order is kept", []uint64{9, 3, 7, 4, 8}, 4, []uint64{9, 7, 8}, []uint64{3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRingBuffer(0)
			for _, n := range tc.pushed {
				r.Push(SegmentState{SegNo: n, Path: "p"})
			}
			removed := r.Remove(tc.through)
			if got := entryNos(removed); !slices.Equal(got, tc.wantRemoved) {
				t.Errorf("removed %v, want %v", got, tc.wantRemoved)
			}
			if got := ringNos(r); !slices.Equal(got, tc.wantKept) {
				t.Errorf("kept %v, want %v", got, tc.wantKept)
			}
			if r.Len() != len(tc.wantKept) {
				t.Errorf("Len = %d, want %d", r.Len(), len(tc.wantKept))
			}

			// Every kept number is found at its new slot: pushing it again
			// replaces it and adds nothing.
			for _, n := range tc.wantKept {
				if isNew, _ := r.Push(SegmentState{SegNo: n, Path: "again"}); isNew {
					t.Errorf("pushing the held %d again added an entry", n)
				}
			}
			if got := ringNos(r); !slices.Equal(got, tc.wantKept) {
				t.Errorf("after replacing every kept entry: %v, want %v", got, tc.wantKept)
			}
			for _, s := range r.Snapshot() {
				if s.Path != "again" {
					t.Errorf("segment %d was not replaced in place", s.SegNo)
				}
			}
			// A removed number is new again, and appended.
			for _, n := range tc.wantRemoved {
				if isNew, _ := r.Push(SegmentState{SegNo: n}); !isNew {
					t.Errorf("pushing the removed %d replaced an entry", n)
				}
			}
			if got, want := ringNos(r), append(slices.Clone(tc.wantKept), tc.wantRemoved...); !slices.Equal(got, want) {
				t.Errorf("after pushing the removed back: %v, want %v", got, want)
			}
		})
	}
}

// A ring that has been emptied takes new segments as a new ring does.
func TestRingBufferRemoveEverythingThenPush(t *testing.T) {
	r := NewRingBuffer(0)
	for n := uint64(1); n <= 3; n++ {
		r.Push(SegmentState{SegNo: n})
	}
	r.Remove(3)
	for n := uint64(4); n <= 5; n++ {
		if isNew, _ := r.Push(SegmentState{SegNo: n}); !isNew {
			t.Errorf("segment %d was not new", n)
		}
	}
	if got := ringNos(r); !slices.Equal(got, []uint64{4, 5}) || r.Len() != 2 {
		t.Errorf("ring holds %v (Len %d), want [4 5]", got, r.Len())
	}
}

// A bounded ring's slots are the ring's own: Remove cannot be used on it.
func TestRingBufferRemoveRefusesABoundedRing(t *testing.T) {
	r := NewRingBuffer(4)
	r.Push(SegmentState{SegNo: 1})
	defer func() {
		if recover() == nil {
			t.Error("Remove on a bounded ring did not panic")
		}
		if got := ringNos(r); !slices.Equal(got, []uint64{1}) {
			t.Errorf("the bounded ring changed: %v", got)
		}
	}()
	r.Remove(1)
}
