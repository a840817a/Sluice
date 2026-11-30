package pipeline

import (
	"testing"

	"github.com/a840817a/sluice/internal/index"
)

// retainedFrom says where an index has let go of a representation's
// segments: past the newest it expired, or from the oldest of a full ring.
// While it has let go of nothing it is 0, so the records of segments
// withheld before the first stored one are not taken for aged-out ones.
func TestRetainedFrom(t *testing.T) {
	held := func(from, to uint64, expiredThrough uint64) []index.SegmentState {
		var out []index.SegmentState
		for n := from; n <= to; n++ {
			s := index.SegmentState{SegNo: n, Status: index.StatusPublished}
			if n <= expiredThrough {
				s.Status = index.StatusExpired
			}
			out = append(out, s)
		}
		return out
	}
	full := uint64(index.LiveRingCapacity)
	for _, tc := range []struct {
		name string
		held []index.SegmentState
		want uint64
	}{
		{"nothing let go of", held(5, 20, 0), 0},
		{"some expired", held(5, 20, 9), 10},
		{"full ring", held(300, 300+full-1, 0), 300},
		{"full ring with expired", held(300, 300+full-1, 310), 311},
		{"empty", nil, 0},
	} {
		if got := retainedFrom(tc.held); got != tc.want {
			t.Errorf("%s: retainedFrom = %d, want %d", tc.name, got, tc.want)
		}
	}
}
