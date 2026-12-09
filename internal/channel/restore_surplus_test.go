package channel

import (
	"testing"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// Each way the channel package builds an index from disk collects files only
// where the resolved history is window with cleanup on_expire and the channel
// is live: the live restore (restoreIndex), and the VOD rebuilds of a
// restored VOD and of the transition (rebuildVODIndex) and the refetch, which
// all use an unbounded index. The same directory is rebuilt under each, then
// one segment is committed, as ingest would, and what that commit hands back
// for deletion is counted.
func TestRestoreIndexCollectsOnlyWhereTheSettingsDeleteExpired(t *testing.T) {
	const tsScale = 90000
	for _, tc := range []struct {
		name    string
		history gocfg.HistoryMode
		cleanup gocfg.CleanupMode
		vod     bool
		want    int // paths the first commit reports
	}{
		{"live window on_expire", gocfg.HistoryWindow, gocfg.CleanupOnExpire, false, 82},
		{"live window disabled", gocfg.HistoryWindow, gocfg.CleanupDisabled, false, 0},
		{"live all on_expire", gocfg.HistoryAll, gocfg.CleanupOnExpire, false, 0},
		{"live limited on_expire", gocfg.HistoryLimited, gocfg.CleanupOnExpire, false, 0},
		{"VOD window on_expire", gocfg.HistoryWindow, gocfg.CleanupOnExpire, true, 0},
		{"VOD all", gocfg.HistoryAll, gocfg.CleanupOnExpire, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			loc := store.RepLocation{DataDir: dir, ChannelID: "ch", PeriodID: "0", MediaType: "video", ASID: "0", RepID: "v0"}
			for n := uint64(0); n <= 200; n++ {
				if err := store.Write(loc.SegmentPath(n, store.ExtTS), []byte{0x47, byte(n)}); err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					continue // 0.ts has no record: the rebuild cannot place it
				}
				m := store.SegmentMeta{SegNo: n, StartPTS: int64(n) * 2 * tsScale, EndPTS: int64(n+1) * 2 * tsScale, Timescale: tsScale}
				if err := loc.AppendRecord(m); err != nil {
					t.Fatal(err)
				}
			}

			var gw gocfg.Config
			gw.Store.DataDir, gw.Store.Cleanup, gw.Store.History = dir, tc.cleanup, tc.history
			cfg := Config{IsVOD: tc.vod}
			ci := restoreIndex(channelGatewayConfig(gw, cfg), "ch", cfg)
			rep := ci.FindRep("0", "0", "v0")
			if rep == nil {
				t.Fatal("the representation was not rebuilt")
			}
			if tc.vod && len(rep.Held()) != 200 {
				t.Errorf("a VOD index holds %d segments, want all 200", len(rep.Held()))
			}

			res := ci.Commit(index.RepRef{PeriodID: "0", ASID: "0", RepID: "v0", MediaType: "video"}, index.SegmentState{
				SegNo: 201, Path: loc.SegmentPath(201, store.ExtTS), StartPTS: 201 * 2 * tsScale, EndPTS: 202 * 2 * tsScale, Timescale: tsScale,
			})
			if len(res.Removed) != tc.want {
				t.Errorf("the first commit reports %d files for deletion, want %d", len(res.Removed), tc.want)
			}
		})
	}
}
