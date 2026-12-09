package pipeline

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// orphanChannel is channel "ch" under keep_all_segments: false and the given
// cleanup mode, with a window deep enough that nothing expires by time: only
// the 120-segment ring bounds the index.
func orphanConfig(dir string, cleanup config.CleanupMode) config.Config {
	return config.Config{
		Store:  windowStore(config.StoreConfig{DataDir: dir, Cleanup: cleanup}),
		Window: config.WindowConfig{Depth: 24 * time.Hour},
	}
}

// startOrphanChannel is what a (re)start does: a bounded index rebuilt from
// disk, handed to a processor (channel.restoreIndex + newIngestPipeline).
func startOrphanChannel(t *testing.T, cfg config.Config) (*Processor, *index.ChannelIndex) {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishImmediately, Retention(cfg))
	if err := index.RebuildFromDisk(ci, cfg.Store.DataDir, "ch"); err != nil {
		t.Fatal(err)
	}
	return NewProcessor(cfg, "ch", ci, queue.NewBroker(16)), ci
}

func ingestRange(p *Processor, from, to uint64) {
	for n := from; n <= to; n++ {
		task := tsTimedTask(n)
		task.PersistMeta = true // as an HLS channel's tasks do; MPEG-TS cannot be rebuilt without it
		p.handle(fetch.Result{Task: task, Data: tsOfPackets(2)})
	}
}

// storedFile is one segment file (or .tmp- leftover) on disk.
type storedFile struct {
	path string
	rep  string
	no   uint64 // 0 for a temp file
	size int64
}

func filesOnDisk(t *testing.T, dir string) []storedFile {
	t.Helper()
	var out []storedFile
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rep, _ := filepath.Rel(dir, filepath.Dir(path))
		if strings.HasPrefix(d.Name(), ".tmp-") {
			out = append(out, storedFile{path, rep, 0, info.Size()})
		} else if no, _, ok := store.ParseSegmentFile(d.Name()); ok {
			out = append(out, storedFile{path, rep, no, info.Size()})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// orphans lists the stored files no index entry covers.
func orphans(t *testing.T, dir string, ci *index.ChannelIndex) []storedFile {
	t.Helper()
	covered := map[string]bool{}
	rep := ci.FindRep("0", "0", "v0")
	if rep != nil {
		for _, s := range append(rep.Committed(), rep.Published()...) {
			covered[filepath.Clean(s.Path)] = true
		}
	}
	var out []storedFile
	for _, f := range filesOnDisk(t, dir) {
		if !covered[filepath.Clean(f.path)] {
			out = append(out, f)
		}
	}
	return out
}

// reportOrphans fails the test, naming every uncovered file, if there are any.
func reportOrphans(t *testing.T, got []storedFile) {
	t.Helper()
	if len(got) == 0 {
		return
	}
	byRep := map[string][]storedFile{}
	for _, f := range got {
		byRep[f.rep] = append(byRep[f.rep], f)
	}
	for rep, fs := range byRep {
		var bytes int64
		var nos []string
		for _, f := range fs {
			bytes += f.size
			if f.no == 0 {
				nos = append(nos, filepath.Base(f.path))
			} else {
				nos = append(nos, fmt.Sprint(f.no))
			}
		}
		sort.Strings(nos)
		t.Errorf("ORPHANS in %s: %d files, %d bytes, never deleted: %s", rep, len(fs), bytes, strings.Join(nos, ","))
	}
}

const ring = index.LiveRingCapacity

// The detector can fail: one old segment file planted by hand is found.
func TestOrphanDetectorFindsAPlantedFile(t *testing.T) {
	dir := t.TempDir()
	cfg := orphanConfig(dir, config.CleanupOnExpire)
	p, ci := startOrphanChannel(t, cfg)
	ingestRange(p, 1, 10)
	if got := orphans(t, dir, ci); len(got) != 0 {
		t.Fatalf("clean ingest already shows orphans: %+v", got)
	}
	loc := location(dir, tsTimedTask(1))
	if err := os.WriteFile(loc.SegmentPath(5000, store.ExtTS), tsOfPackets(2), 0o644); err != nil {
		t.Fatal(err)
	}
	got := orphans(t, dir, ci)
	if len(got) != 1 || got[0].no != 5000 {
		t.Fatalf("planted file not the only orphan: %+v", got)
	}
}

// cleanup: on_expire, one run, a clean stop, a restart: the ring evicts and
// the files go. (Side check 1: ring eviction deletes.)
func TestOrphansAfterCleanStopAndRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := orphanConfig(dir, config.CleanupOnExpire)
	p, _ := startOrphanChannel(t, cfg)
	ingestRange(p, 1, ring+80)
	if n := len(filesOnDisk(t, dir)); n != ring {
		t.Fatalf("after a running channel passed the ring, %d files on disk, want %d (eviction should delete)", n, ring)
	}

	p, ci := startOrphanChannel(t, cfg) // restart
	ingestRange(p, ring+81, ring+120)
	reportOrphans(t, orphans(t, dir, ci))
}

// More than a ring of files on disk at start, then cleanup: on_expire.
// What leaves it that way: a crash that left them (or a config change from
// cleanup: disabled).
func TestOrphansWhenMoreThanARingIsOnDiskAtRestart(t *testing.T) {
	for _, from := range []config.CleanupMode{config.CleanupDisabled} {
		t.Run("from_"+string(from), func(t *testing.T) {
			dir := t.TempDir()
			// First run keeps everything on disk.
			p, _ := startOrphanChannel(t, orphanConfig(dir, from))
			ingestRange(p, 1, ring+80)
			if n := len(filesOnDisk(t, dir)); n != ring+80 {
				t.Fatalf("setup: %d files, want %d", n, ring+80)
			}

			// Restart under on_expire; ingest more so expiry runs.
			cfg := orphanConfig(dir, config.CleanupOnExpire)
			p, ci := startOrphanChannel(t, cfg)
			ingestRange(p, ring+81, ring+120)
			reportOrphans(t, orphans(t, dir, ci))
		})
	}
}

// A .tmp-* file a crash left in a representation directory (store.Write
// removes it only on an error return, not on a kill) is swept by nothing.
func TestOrphansTmpFileLeftByACrash(t *testing.T) {
	dir := t.TempDir()
	cfg := orphanConfig(dir, config.CleanupOnExpire)
	p, _ := startOrphanChannel(t, cfg)
	ingestRange(p, 1, 10)
	tmp := filepath.Join(location(dir, tsTimedTask(1)).Dir(), ".tmp-crashed123")
	if err := os.WriteFile(tmp, tsOfPackets(2), 0o644); err != nil {
		t.Fatal(err)
	}

	p, ci := startOrphanChannel(t, cfg) // restart
	ingestRange(p, ring+11, ring+60)    // the ring turns over: expiry runs
	reportOrphans(t, orphans(t, dir, ci))
}
