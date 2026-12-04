package channel

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// A republish after withheld segments are fetched stores more segments than
// the VOD held when it was entered. When the source gave no total, enterVOD
// took the stored count as the total, so the republish has to carry the total
// with it: a card must never read N of M segments with N above M. A total the
// source declared is left alone.
func TestRepublishVODKeepsTotalAtOrAboveStored(t *testing.T) {
	tests := []struct {
		name          string
		declaredTotal uint64 // 0: the source gave none
		wantTotal     func(stored uint64) uint64
	}{
		{"total taken from the stored count follows it", 0, func(stored uint64) uint64 { return stored }},
		{"source-declared total stays", 100, func(uint64) uint64 { return 100 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := managerForTransition(t)
			rt := registerRuntime(t, m, "ch", ModeVOD)
			seedClearPeriod(t, m.gwCfg.Store.DataDir, "ch", "p")

			// The last video segment is the withheld one: not on disk when the
			// VOD is entered, fetched before the republish.
			loc := exportLoc(m.gwCfg.Store.DataDir, "ch", "p", clearReps[0])
			seg := loc.SegmentPath(uint64(clearReps[0].segments), store.ExtFMP4)
			aside := filepath.Join(t.TempDir(), "aside")
			if err := os.Rename(seg, aside); err != nil {
				t.Fatal(err)
			}
			vodCI := index.NewChannelIndex(publishPolicy(rt.Config()), index.Retention{})
			if err := index.RebuildFromDisk(vodCI, m.gwCfg.Store.DataDir, "ch"); err != nil {
				t.Fatal(err)
			}
			rt.Progress.SeedStored(storedSegments(vodCI))
			if tt.declaredTotal > 0 {
				rt.Progress.SetExpectedTotal(tt.declaredTotal)
			}
			rt.enterVOD(vodCI, false)
			before := storedSegments(vodCI)

			if err := os.Rename(aside, seg); err != nil {
				t.Fatal(err)
			}
			if _, whole := m.publishVOD(context.Background(), rt, publishRefetched); !whole {
				t.Fatal("refetched publication not whole")
			}

			p := buildStatus(rt).Progress
			if p == nil {
				t.Fatal("status has no progress")
			}
			if p.SegmentsStored <= before {
				t.Fatalf("stored = %d after republish, was %d: the fetch added nothing", p.SegmentsStored, before)
			}
			if !p.TotalKnown {
				t.Fatal("total is not known")
			}
			if want := tt.wantTotal(p.SegmentsStored); p.TotalSegments != want {
				t.Errorf("stored %d of total %d, want total %d", p.SegmentsStored, p.TotalSegments, want)
			}
			if p.SegmentsStored > p.TotalSegments {
				t.Errorf("stored %d exceeds total %d", p.SegmentsStored, p.TotalSegments)
			}
		})
	}
}
