package pipeline

import (
	"os"
	"testing"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/store"
)

// historyConfig is orphanConfig under another history mode.
func historyConfig(dir string, history config.HistoryMode, cleanup config.CleanupMode) config.Config {
	cfg := orphanConfig(dir, cleanup)
	cfg.Store.History = history
	return cfg
}

// Collecting what the index lets go of at a restart must never delete what
// the operator's settings keep: a channel that keeps everything, or that
// expires without deleting, loses no file however many are on disk.
func TestRestartDeletesNothingWhenTheSettingsKeepFiles(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history config.HistoryMode
		cleanup config.CleanupMode
	}{
		{"window, cleanup disabled", config.HistoryWindow, config.CleanupDisabled},
		{"all, on_expire", config.HistoryAll, config.CleanupOnExpire},
		{"limited, on_expire", config.HistoryLimited, config.CleanupOnExpire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p, _ := startOrphanChannel(t, historyConfig(dir, tc.history, tc.cleanup))
			ingestRange(p, 1, ring+80)

			p, _ = startOrphanChannel(t, historyConfig(dir, tc.history, tc.cleanup))
			ingestRange(p, ring+81, ring+140)
			if n := len(filesOnDisk(t, dir)); n != ring+140 {
				t.Errorf("%d files on disk after the restart, want all %d", n, ring+140)
			}
		})
	}
}

// A representation the rebuild cannot read (here: its MPEG-TS segments have
// no sidecar records) collects nothing, at the rebuild or at any commit
// after it.
func TestRestartKeepsFilesTheRebuildCouldNotRead(t *testing.T) {
	dir := t.TempDir()
	p, _ := startOrphanChannel(t, orphanConfig(dir, config.CleanupDisabled))
	ingestRange(p, 1, ring+80)
	if err := os.Remove(location(dir, tsTimedTask(1)).SidecarPath()); err != nil {
		t.Fatal(err)
	}

	p, ci := startOrphanChannel(t, orphanConfig(dir, config.CleanupOnExpire))
	if rep := ci.FindRep("0", "0", "v0"); rep != nil && len(rep.Held()) != 0 {
		t.Fatalf("the rebuild read %d segments with no records", len(rep.Held()))
	}
	ingestRange(p, ring+81, ring+120)
	if n := len(filesOnDisk(t, dir)); n != ring+120 {
		t.Errorf("%d files on disk, want all %d", n, ring+120)
	}
}

// What the restart collects goes through the one delete path: the usage meter
// hears of each file removed once, with its size, and DASH planning is told
// the numbers were let go.
func TestRestartReportsEverySurplusFileToTheMeter(t *testing.T) {
	dir := t.TempDir()
	p, _ := startOrphanChannel(t, orphanConfig(dir, config.CleanupDisabled))
	ingestRange(p, 1, ring+80)
	// A file the rebuild cannot place, below what the ring will hold.
	odd := location(dir, tsTimedTask(1)).SegmentPath(0, store.ExtTS)
	if err := os.WriteFile(odd, tsOfPackets(5), 0o644); err != nil {
		t.Fatal(err)
	}

	p, ci := startOrphanChannel(t, orphanConfig(dir, config.CleanupOnExpire))
	meter := &recordedUsage{}
	p.SetUsage(meter)
	if got := ci.FindRep("0", "0", "v0").LetGo(); got != 80 {
		t.Errorf("letGo = %d after the rebuild, want 80", got)
	}
	if n := len(filesOnDisk(t, dir)); n != ring+81 {
		t.Fatalf("the rebuild deleted files: %d on disk, want %d", n, ring+81)
	}

	ingestRange(p, ring+81, ring+81) // one commit: collects 0..80 and evicts 81
	counts := map[int64]int{}
	for _, n := range meter.lost {
		counts[n]++
	}
	if counts[376] != 81 || counts[5*188] != 1 || len(meter.lost) != 82 {
		t.Errorf("Lost heard %v, want 81 files of 376 bytes and 1 of 940", counts)
	}
	if n := len(filesOnDisk(t, dir)); n != ring {
		t.Errorf("%d files on disk, want %d", n, ring)
	}
}
