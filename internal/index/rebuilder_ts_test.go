package index

import (
	"testing"

	"github.com/a840817a/sluice/internal/store"
)

const tsTimescale = 90000

// writeTSRep lays out n MPEG-TS segments plus their sidecar for one
// representation, as the processor would have on disk.
func writeTSRep(t *testing.T, dataDir, channelID string, n int, withKey bool) {
	t.Helper()
	for i := 0; i < n; i++ {
		segNo := uint64(i)
		path := store.RepLocation{DataDir: dataDir, ChannelID: channelID, PeriodID: "0", MediaType: "video", ASID: "0", RepID: "v0"}.SegmentPath(segNo, store.ExtTS)
		if err := store.Write(path, []byte{0x47, byte(i)}); err != nil {
			t.Fatalf("write segment: %v", err)
		}
		m := store.SegmentMeta{
			SegNo:         segNo,
			StartPTS:      int64(i) * 4 * tsTimescale,
			EndPTS:        int64(i+1) * 4 * tsTimescale,
			Timescale:     tsTimescale,
			Discontinuity: i == 2,
		}
		if withKey {
			m.KeyURI = "https://drm.example.com/k1.bin"
			m.IV = []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, byte(i)}
		}
		side := store.RepLocation{DataDir: dataDir, ChannelID: channelID, PeriodID: "0", MediaType: "video", ASID: "0", RepID: "v0"}.SidecarPath()
		if err := store.AppendSegmentMeta(side, m); err != nil {
			t.Fatalf("append meta: %v", err)
		}
	}
}

// publishedSegs returns the published segments of the only representation.
func publishedSegs(t *testing.T, ci *ChannelIndex) []SegmentState {
	t.Helper()
	var out []SegmentState
	ci.mu.RLock()
	defer ci.mu.RUnlock()
	for _, ps := range ci.periods {
		ps.mu.RLock()
		for _, as := range ps.adaptationSets {
			as.mu.RLock()
			for _, rep := range as.reps {
				out = append(out, rep.Published()...)
			}
			as.mu.RUnlock()
		}
		ps.mu.RUnlock()
	}
	return out
}

func TestRebuildKeepsNewestTSSegmentsWhenRingIsBounded(t *testing.T) {
	// Directory listings are lexical, so "10.ts" comes before "2.ts". Committing
	// in that order into a bounded ring would retain an arbitrary subset rather
	// than the newest segments.
	dir := t.TempDir()
	writeTSRep(t, dir, "ch1", 20, false)

	ci := NewChannelIndex(PublishAVBarrier, Retention{})
	ci.ringCap = 5
	if err := RebuildFromDisk(ci, dir, "ch1"); err != nil {
		t.Fatalf("rebuild: %v", err)
	}

	segs := publishedSegs(t, ci)
	if len(segs) != 5 {
		t.Fatalf("restored %d segments, want the ring capacity of 5", len(segs))
	}
	for _, s := range segs {
		if s.SegNo < 15 {
			t.Errorf("segment %d retained; the newest 5 (15..19) were expected", s.SegNo)
		}
	}
}
