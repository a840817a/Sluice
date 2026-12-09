package channel

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/a840817a/sluice/internal/diskusage"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/store"
)

// dirBytes sums the regular files under dir, counting the ones under its
// exports/ directory apart; it is the test's own measurement, independent of
// the tracker's.
func dirBytes(t *testing.T, dir string) (data, exports int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if rel, _ := filepath.Rel(dir, path); filepath.Dir(rel) == export.DirName || filepath.HasPrefix(rel, export.DirName+string(filepath.Separator)) {
			exports += info.Size()
		} else {
			data += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return data, exports
}

// eventuallyUsage polls until cond holds. The tracker walks on its own
// goroutine; what these tests wait for is a walk that something asked for.
func eventuallyUsage(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func figuresOf(m *Manager, id string) (diskusage.Figures, bool) { return m.usage.Figures(id) }

// A configured channel's status reports its directory once a walk has
// finished, running or not, and a channel with no directory holds 0/0.
func TestStatusReportsDiskAfterTheFirstWalk(t *testing.T) {
	m, _, dataDir := bigVOD(t, 2)
	if err := m.store.Put("idle", Config{SourceURL: "http://127.0.0.1:1/m.mpd"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c", "idle"} {
		if info, _ := m.Channel(id); info.Status.Disk != nil {
			t.Fatalf("%s reports disk %+v before any walk", id, info.Status.Disk)
		}
	}

	m.usage.WalkAll()

	wantData, wantExports := dirBytes(t, filepath.Join(dataDir, "c"))
	if wantData == 0 {
		t.Fatal("the fixture channel holds no data")
	}
	info, _ := m.Channel("c")
	if d := info.Status.Disk; d == nil || d.DataBytes != wantData || d.ExportBytes != wantExports {
		t.Errorf("running channel disk = %+v, want data %d exports %d", d, wantData, wantExports)
	}
	idle, _ := m.Channel("idle")
	if idle.Status.Running {
		t.Fatal("the idle channel is running")
	}
	if d := idle.Status.Disk; d == nil || *d != (DiskStats{}) {
		t.Errorf("stopped channel disk = %+v, want 0/0", d)
	}
	if got := m.Channels()["c"].Status.Disk; got == nil {
		t.Error("the channel list leaves disk out")
	}
}

// An Export that finishes or is deleted, and a purge, each ask for a walk of
// the channel's directory: the figures follow with nothing else walking.
func TestExportsAndPurgeAskForAWalk(t *testing.T) {
	m, _, dataDir := bigVOD(t, 1)
	m.usage.Start(context.Background())
	t.Cleanup(m.usage.Stop)
	chDir := filepath.Join(dataDir, "c")
	eventuallyUsage(t, "the first walk", func() bool { _, ok := figuresOf(m, "c"); return ok })

	job, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	job = waitJob(t, m, job.ID, export.StateCompleted)
	if job.SizeBytes == 0 {
		t.Fatal("the export is empty")
	}
	// The Export's metadata file is under exports/ too.
	_, wantExports := dirBytes(t, chDir)
	if wantExports <= job.SizeBytes {
		t.Fatalf("exports/ holds %d bytes, want the file's %d and its metadata", wantExports, job.SizeBytes)
	}
	eventuallyUsage(t, "a walk after the export finished", func() bool {
		f, _ := figuresOf(m, "c")
		return f.Export == wantExports
	})

	if err := m.Delete("c", DeleteOptions{PurgeData: true}); err != nil {
		t.Fatal(err)
	}
	// Deleting the channel marks its Exports' metadata, so their size moved.
	data, wantExports := dirBytes(t, chDir)
	if data != 0 || wantExports == 0 {
		t.Fatalf("after the purge the directory holds data %d exports %d, want 0 and the Exports", data, wantExports)
	}
	eventuallyUsage(t, "a walk after the purge", func() bool {
		rep := m.DiskUsage()
		return len(rep.Leftovers) == 1 && rep.Leftovers[0] == diskusage.Leftover{
			Name: "c", Figures: diskusage.Figures{Data: 0, Export: wantExports},
		}
	})

	if err := m.Exports().Delete(job.ID); err != nil {
		t.Fatal(err)
	}
	eventuallyUsage(t, "a walk after the export was deleted", func() bool { return m.DiskUsage().Used == 0 })
}

// failingWriter refuses every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk on fire") }

// A failed Export asks for a walk too: whatever is in exports/ by then is
// measured.
func TestFailedExportAsksForAWalk(t *testing.T) {
	m, _, dataDir := bigVOD(t, 1)
	m.usage.Start(context.Background())
	t.Cleanup(m.usage.Stop)
	eventuallyUsage(t, "the first walk", func() bool { _, ok := figuresOf(m, "c"); return ok })

	exports := filepath.Join(dataDir, "c", export.DirName)
	if err := os.MkdirAll(exports, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(exports, "stray"), make([]byte, 77), 0o600); err != nil {
		t.Fatal(err)
	}
	m.exports.WrapWriter = func(io.Writer) io.Writer { return failingWriter{} }
	job, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, job.ID, export.StateFailed)
	eventuallyUsage(t, "a walk after the export failed", func() bool {
		f, _ := figuresOf(m, "c")
		_, want := dirBytes(t, filepath.Join(dataDir, "c"))
		return want >= 77 && f.Export == want
	})
}

// A channel's transition to VOD ends with a walk, which counts what the
// transition wrote that no segment reported.
func TestVODTransitionAsksForAWalk(t *testing.T) {
	origin := startEndedHLSOrigin(t, 3)
	m, st, dataDir := managerWithStore(t)
	cfg := Config{SourceURL: origin.URL + "/master.m3u8", SourceType: SourceHLS, Enabled: true}
	if err := st.Put("ch", cfg); err != nil {
		t.Fatal(err)
	}
	m.usage.Start(context.Background())
	t.Cleanup(m.usage.Stop)
	eventuallyUsage(t, "the first walk", func() bool { _, ok := figuresOf(m, "ch"); return ok })

	rt, err := m.startForTest(context.Background(), "ch", cfg)
	if err != nil {
		t.Fatal(err)
	}
	waitForMode(t, rt, ModeVOD, 15*time.Second)

	eventuallyUsage(t, "the walk the transition asks for", func() bool {
		f, _ := figuresOf(m, "ch")
		data, _ := dirBytes(t, store.ChannelDir(dataDir, "ch"))
		return data > 0 && f.Data == data
	})
}

// channelSeries counts the mpd_channel_disk_bytes series of channel id.
func channelSeries(t *testing.T, id string) int {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, fam := range families {
		if fam.GetName() != "mpd_channel_disk_bytes" {
			continue
		}
		for _, metric := range fam.GetMetric() {
			for _, l := range metric.GetLabel() {
				if l.GetName() == "channel" && l.GetValue() == id {
					n++
				}
			}
		}
	}
	return n
}

// A walked channel has its two series, and deleting the channel removes them
// for good, with or without the purge.
func TestDeleteRemovesTheChannelsDiskSeries(t *testing.T) {
	for _, purge := range []bool{false, true} {
		m, _, _ := bigVOD(t, 1)
		m.usage.WalkAll()
		if got := channelSeries(t, "c"); got != 2 {
			t.Fatalf("purge %v: %d series for a walked channel, want 2", purge, got)
		}
		if err := m.Delete("c", DeleteOptions{PurgeData: purge}); err != nil {
			t.Fatal(err)
		}
		if got := channelSeries(t, "c"); got != 0 {
			t.Errorf("purge %v: %d series left after the delete", purge, got)
		}
		m.usage.Stop()
	}
}

// Boot starts the tracker's goroutine and StopAll ends it, whatever context
// Boot was given. Boot only creates the goroutines; until the scheduler runs
// them their stacks name sync.WaitGroup.Go, not the tracker, so the test
// waits for them rather than reading the stacks once. StopAll waits for them
// to return, so the check after it needs no wait.
func TestStopAllEndsTheTracker(t *testing.T) {
	m := newTestManager(t, gocfgFor(t.TempDir()))
	m.Boot(context.Background())
	eventuallyUsage(t, "Boot to start the tracker", trackerRuns)
	m.StopAll()
	if trackerRuns() {
		t.Error("the tracker's goroutine still runs after StopAll")
	}
}

func trackerRuns() bool {
	buf := make([]byte, 1<<20)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "diskusage.(*Tracker).run")
}

// The segments a started channel stores reach its figure through the
// processor Manager.start builds, byte for byte, with no walk to correct them.
func TestIngestedSegmentsMoveTheFigure(t *testing.T) {
	origin := startEndedHLSOrigin(t, 3)
	m, st, dataDir := managerWithStore(t)
	cfg := Config{SourceURL: origin.URL + "/master.m3u8", SourceType: SourceHLS, Enabled: true}
	if err := st.Put("ch", cfg); err != nil {
		t.Fatal(err)
	}
	m.usage.WalkAll()
	rt, err := m.startForTest(context.Background(), "ch", cfg)
	if err != nil {
		t.Fatal(err)
	}
	eventuallyUsage(t, "three stored segments", func() bool { return rt.Progress.Snapshot().SegmentsStored == 3 })

	var segments int64
	err = filepath.WalkDir(filepath.Join(dataDir, "ch"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".ts" {
			return err
		}
		info, err := d.Info()
		segments += info.Size()
		return err
	})
	if err != nil || segments == 0 {
		t.Fatalf("segment files hold %d bytes: %v", segments, err)
	}
	if f, _ := figuresOf(m, "ch"); f.Data != segments {
		t.Errorf("figure = %d, the segment files hold %d", f.Data, segments)
	}
}

// A channel created after the first walk is walked at once, not an hour later.
func TestCreateAsksForAWalk(t *testing.T) {
	m := newTestManager(t, gocfgFor(t.TempDir()))
	t.Cleanup(m.StopAll)
	if err := m.store.Put("seed", deadChannel()); err != nil {
		t.Fatal(err)
	}
	m.usage.Start(context.Background())
	t.Cleanup(m.usage.Stop)
	eventuallyUsage(t, "the first walk", func() bool { _, ok := figuresOf(m, "seed"); return ok })

	if err := m.Create(context.Background(), "fresh", deadChannel()); err != nil {
		t.Fatal(err)
	}
	eventuallyUsage(t, "a walk of the new channel", func() bool {
		f, ok := figuresOf(m, "fresh")
		return ok && f == diskusage.Figures{}
	})
}
