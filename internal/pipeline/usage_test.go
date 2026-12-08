package pipeline

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/diskusage"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/queue"
)

// tsOfPackets is a valid MPEG-TS segment of n packets.
func tsOfPackets(n int) []byte {
	out := make([]byte, n*188)
	for p := 0; p < n; p++ {
		out[p*188] = 0x47
	}
	return out
}

// tsTimedTask is segment n of a 2 s MPEG-TS representation.
func tsTimedTask(n uint64) *queue.SegmentTask {
	task := videoTask(n, queue.FormatTS)
	task.Timescale, task.Duration, task.StartPTS = 1000, 2000, int64(n)*2000
	return task
}

// segmentBytesOnDisk sums the .ts files under dir, found independently of
// the tracker.
func segmentBytesOnDisk(t *testing.T, dir string) int64 {
	t.Helper()
	var sum int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".ts") {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		sum += info.Size()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// usageProcessor is a Processor for channel "ch" that reports to a tracker
// whose figure for "ch" starts at its walked 0.
func usageProcessor(t *testing.T, ret index.Retention) (*Processor, *diskusage.Tracker, string) {
	t.Helper()
	dir := t.TempDir()
	tracker := diskusage.New(dir, func() []string { return []string{"ch"} },
		func(id string) bool { return id == "ch" }, nil)
	tracker.Walk("ch")
	p := NewProcessor(config.Config{Store: config.StoreConfig{DataDir: dir}}, "ch",
		index.NewChannelIndex(index.PublishImmediately, ret), queue.NewBroker(16))
	p.SetUsage(tracker.Meter("ch"))
	return p, tracker, dir
}

func dataBytes(t *testing.T, tracker *diskusage.Tracker) int64 {
	t.Helper()
	f, ok := tracker.Figures("ch")
	if !ok {
		t.Fatal("no figures for ch")
	}
	return f.Data
}

// A segment the processor stores moves the channel's figure by the bytes of
// its file, and one it stores again, already tracked, moves it by nothing.
func TestProcessorReportsStoredSegmentBytes(t *testing.T) {
	p, tracker, dir := usageProcessor(t, index.Retention{})

	var want int64
	for n, packets := range []int{3, 5, 8} {
		data := tsOfPackets(packets)
		p.handle(fetch.Result{Task: tsTimedTask(uint64(n)), Data: data})
		want += int64(len(data))
		if got := dataBytes(t, tracker); got != want {
			t.Fatalf("after segment %d the figure is %d, want %d", n, got, want)
		}
	}
	p.handle(fetch.Result{Task: tsTimedTask(1), Data: tsOfPackets(5)})
	if got := dataBytes(t, tracker); got != want {
		t.Errorf("a segment stored again moved the figure to %d, want %d", got, want)
	}
	if onDisk := segmentBytesOnDisk(t, dir); onDisk != want {
		t.Errorf("segment files hold %d bytes, the test expected %d", onDisk, want)
	}
}

// What cleanup on_expire removes leaves the figure by exactly the bytes of the
// files removed, so it keeps equal to what the segment files hold.
func TestProcessorReportsExpiredSegmentBytes(t *testing.T) {
	ret := index.Retention{Bounded: true, Window: index.Window{Depth: 4 * time.Second}, DeleteExpired: true}
	p, tracker, dir := usageProcessor(t, ret)

	var written int64
	for n := range 6 {
		data := tsOfPackets(n + 2)
		p.handle(fetch.Result{Task: tsTimedTask(uint64(n)), Data: data})
		written += int64(len(data))
	}
	onDisk := segmentBytesOnDisk(t, dir)
	if onDisk == 0 || onDisk >= written {
		t.Fatalf("the window kept %d of %d written bytes; the test needs some, not all", onDisk, written)
	}
	if got := dataBytes(t, tracker); got != onDisk {
		t.Errorf("the figure is %d, the segment files hold %d", got, onDisk)
	}
}

type recordedUsage struct{ gained, lost []int64 }

func (r *recordedUsage) Gained(n int64) { r.gained = append(r.gained, n) }
func (r *recordedUsage) Lost(n int64)   { r.lost = append(r.lost, n) }

// Reporting a removal never changes it: a file is removed whether or not its
// size is known or worth reporting, and one that stays or was already gone is
// not reported.
func TestRemoveFilesReportsOnlyWhatItRemoved(t *testing.T) {
	dir := t.TempDir()
	gone := filepath.Join(dir, "a.ts")
	if err := os.WriteFile(gone, make([]byte, 376), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.ts")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stuck := filepath.Join(dir, "stuck")
	if err := os.MkdirAll(filepath.Join(stuck, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	paths := []string{gone, filepath.Join(dir, "missing.ts"), stuck, empty}

	// A file the directory's permissions keep us from removing.
	var kept string
	if os.Geteuid() != 0 {
		locked := filepath.Join(dir, "locked")
		kept = filepath.Join(locked, "b.ts")
		if err := os.MkdirAll(locked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(kept, make([]byte, 500), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		paths = append(paths, kept)
	}

	var u recordedUsage
	removeFiles(paths, &u)

	if len(u.lost) != 1 || u.lost[0] != 376 {
		t.Errorf("reported losses %v, want [376]", u.lost)
	}
	for _, path := range []string{gone, empty} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", path, err)
		}
	}
	if _, err := os.Stat(stuck); err != nil {
		t.Errorf("the directory that cannot be removed went missing: %v", err)
	}
	if kept != "" {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("the file the permissions protect went missing: %v", err)
		}
	}
}
