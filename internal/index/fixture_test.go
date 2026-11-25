package index

import (
	"slices"
	"testing"
)

// publishAll commits segs into ref's representation and fails the test if any
// is still held back, as indextest.Publish does for other packages. index's
// own tests cannot import indextest: it imports index.
func publishAll(t *testing.T, ci *ChannelIndex, ref RepRef, segs ...SegmentState) {
	t.Helper()
	for _, s := range segs {
		ci.Commit(ref, 0, s)
	}
	published := ci.Snapshot().Published(ref.PeriodID, ref.ASID, ref.RepID)
	var missing []uint64
	for _, s := range segs {
		if !slices.ContainsFunc(published, func(p SegmentState) bool { return p.SegNo == s.SegNo }) {
			missing = append(missing, s.SegNo)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("segments %v of %s/%s/%s were committed but not published", missing, ref.PeriodID, ref.ASID, ref.RepID)
	}
}
