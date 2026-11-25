package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// bigVOD is a VOD channel "c" whose media is n Periods of the clear fixture:
// enough that the file is written in several pieces.
func bigVOD(t *testing.T, n int) (*Manager, *Runtime, string) {
	t.Helper()
	return vodChannel(t, "c", func(dataDir string) {
		for i := 0; i < n; i++ {
			seedClearPeriod(t, dataDir, "c", fmt.Sprintf("p%02d", i))
		}
	})
}

var fullSel = export.Selection{VideoRep: "v", AudioReps: []string{"a"}}

// gate blocks the first write of an export file until released.
type gate struct {
	w       io.Writer
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate { return &gate{started: make(chan struct{}), release: make(chan struct{})} }

func (g *gate) wrap(w io.Writer) io.Writer { g.w = w; return g }

func (g *gate) open() {
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

func (g *gate) Write(p []byte) (int, error) {
	g.once.Do(func() { close(g.started); <-g.release })
	return g.w.Write(p)
}

func waitJob(t *testing.T, m *Manager, id string, states ...string) export.Job {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := m.GetExport(id); ok {
			for _, s := range states {
				if j.State == s {
					return j
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	j, _ := m.GetExport(id)
	t.Fatalf("export %s never reached %v: %+v %+v", id, states, j, j.Error)
	return export.Job{}
}

func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v (deadlock)", what, d)
	}
}

func exportsOf(dataDir, id string) string { return filepath.Join(dataDir, id, "exports") }

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		if !strings.HasSuffix(e.Name(), ".json") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestExportStartsAndFinishesAndStaysInStatus(t *testing.T) {
	m, _, dataDir := bigVOD(t, 2)
	p, err := m.PreflightExport("c", export.Selection{})
	if err != nil || !p.Eligible {
		t.Fatalf("preflight: %v %+v", err, p.Reasons)
	}
	job, err := m.StartExport("c", p.Default)
	if err != nil {
		t.Fatal(err)
	}
	done := waitJob(t, m, job.ID, export.StateCompleted, export.StateFailed)
	if done.State != export.StateCompleted {
		t.Fatalf("job = %+v %+v", done, done.Error)
	}
	// The newest Export stays in the status after it ended, so a poll that
	// came late still sees how it finished.
	info, _ := m.Channel("c")
	if info.Status.Export == nil || info.Status.Export.ID != job.ID || info.Status.Export.State != export.StateCompleted {
		t.Fatalf("status.export = %+v", info.Status.Export)
	}
	if listed := m.Channels()["c"].Status.Export; listed == nil || listed.ID != job.ID {
		t.Fatalf("the channel list must carry it too: %+v", listed)
	}
	if _, err := os.Stat(filepath.Join(exportsOf(dataDir, "c"), job.ID+".mp4")); err != nil {
		t.Fatal(err)
	}
	if got := m.ListExports("c"); len(got) != 1 {
		t.Fatalf("list = %+v", got)
	}
	if _, err := m.PreflightExport("nope", export.Selection{}); !errors.Is(err, ErrChannelNotFound) {
		t.Fatalf("unknown channel: %v", err)
	}
	if _, err := m.StartExport("nope", fullSel); !errors.Is(err, ErrChannelNotFound) {
		t.Fatalf("unknown channel: %v", err)
	}
}

func TestExportRefusesWhatIsNotVOD(t *testing.T) {
	// A live channel (its origin is unreachable, which does not matter here).
	dataDir := t.TempDir()
	m := newTestManager(t, gocfgFor(dataDir))
	t.Cleanup(m.StopAll)
	if _, err := m.startForTest(context.Background(), "live", Config{SourceURL: "http://127.0.0.1:1/m.mpd", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	_, err := m.StartExport("live", fullSel)
	var rej *ExportRejected
	if !errors.As(err, &rej) || rej.Preflight.Reasons[0].Code != export.CodeNotVOD {
		t.Fatalf("err = %v", err)
	}
	// A configured channel that is not running.
	if err := m.store.Put("off", Config{SourceURL: "http://127.0.0.1:1/m.mpd"}); err != nil {
		t.Fatal(err)
	}
	_, err = m.StartExport("off", fullSel)
	if !errors.As(err, &rej) || rej.Preflight.Reasons[0].Code != export.CodeChannelNotRunning {
		t.Fatalf("err = %v", err)
	}
}

func TestExportReadsTheVODIndexNotTheLiveOne(t *testing.T) {
	m, rt, _ := bigVOD(t, 1)
	before, _ := m.PreflightExport("c", fullSel)
	if !before.Eligible || before.EstimatedBytes == 0 {
		t.Fatalf("before: %+v", before.Reasons)
	}
	// The live index holds a sliding window; give this one a window that has
	// lost everything. Reading it would find no Representations at all.
	rt.Index = index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	if rt.ActiveIndex() == rt.Index {
		t.Fatal("test setup: the VOD channel must serve its VOD index")
	}
	after, _ := m.PreflightExport("c", fullSel)
	if !after.Eligible || after.EstimatedBytes != before.EstimatedBytes {
		t.Fatalf("after: eligible %v bytes %d (want %d), reasons %v",
			after.Eligible, after.EstimatedBytes, before.EstimatedBytes, after.Reasons)
	}
	job, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, m, job.ID, export.StateCompleted, export.StateFailed); j.State != export.StateCompleted || j.SizeBytes == 0 {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
}

func TestExportBlocksRestoreRestartAndRestartingEdits(t *testing.T) {
	m, rt, _ := bigVOD(t, 20)
	g := newGate()
	m.exports.WrapWriter = g.wrap
	t.Cleanup(g.open)
	job, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	<-g.started

	// Without the guards these would stop the channel and wait for the
	// export, which waits for the gate: bounded, so a missing guard fails
	// instead of hanging.
	within(t, 10*time.Second, "RestoreToLive", func() {
		if err := m.RestoreToLive(context.Background(), "c"); !errors.Is(err, ErrExportActive) {
			t.Errorf("RestoreToLive = %v", err)
		}
	})
	within(t, 10*time.Second, "Restart", func() {
		if err := m.Restart(context.Background(), "c"); !errors.Is(err, ErrExportActive) {
			t.Errorf("Restart = %v", err)
		}
	})
	cfg := rt.Config()
	restarting := cfg
	restarting.SourceType = SourceHLS
	within(t, 10*time.Second, "UpdateConfig", func() {
		if _, err := m.UpdateConfig(context.Background(), "c", restarting); !errors.Is(err, ErrExportActive) {
			t.Errorf("UpdateConfig with a restart = %v", err)
		}
	})
	// An edit that applies in place does not restart the channel.
	hot := cfg
	hot.Title = "renamed"
	if res, err := m.UpdateConfig(context.Background(), "c", hot); err != nil || res.Restarted {
		t.Fatalf("hot edit = %+v %v", res, err)
	}
	if m.Get("c") != rt || rt.Mode() != ModeVOD {
		t.Fatal("the channel must have been left alone")
	}

	g.open()
	if j := waitJob(t, m, job.ID, export.StateCompleted, export.StateFailed); j.State != export.StateCompleted {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if err := m.Restart(context.Background(), "c"); err != nil {
		t.Fatalf("Restart after the export = %v", err)
	}
}

func TestExportWaitsForAConversionThenWritesAndAConversionWaitsForTheExport(t *testing.T) {
	t.Run("export waits for a conversion", func(t *testing.T) {
		m, rt, _ := bigVOD(t, 1)
		rt.mediaMu.Lock() // a conversion swapping directories
		job, err := m.StartExport("c", fullSel)
		if err != nil {
			rt.mediaMu.Unlock()
			t.Fatal(err)
		}
		waitJob(t, m, job.ID, export.StateRunning)
		time.Sleep(150 * time.Millisecond)
		if j, _ := m.GetExport(job.ID); j.State != export.StateRunning || (j.Progress != nil && j.Progress.TotalBytes != 0) {
			rt.mediaMu.Unlock()
			t.Fatalf("the export must wait for the media lock: %+v", j)
		}
		rt.mediaMu.Unlock()
		if j := waitJob(t, m, job.ID, export.StateCompleted, export.StateFailed); j.State != export.StateCompleted {
			t.Fatalf("job = %+v %+v", j, j.Error)
		}
	})
	t.Run("conversion waits for the export", func(t *testing.T) {
		m, rt, _ := bigVOD(t, 20)
		g := newGate()
		m.exports.WrapWriter = g.wrap
		t.Cleanup(g.open)
		job, _ := m.StartExport("c", fullSel)
		<-g.started
		var swappedAfterExport atomic.Bool
		swapped := make(chan struct{})
		go func() {
			defer close(swapped)
			_ = rt.exclusiveMedia(context.Background(), func() error {
				j, _ := m.GetExport(job.ID)
				swappedAfterExport.Store(j.State == export.StateCompleted)
				return nil
			})
		}()
		select {
		case <-swapped:
			t.Fatal("the swap ran while the export held the media")
		case <-time.After(150 * time.Millisecond):
		}
		g.open()
		<-swapped
		if !swappedAfterExport.Load() {
			t.Fatal("the swap ran before the export finished")
		}
	})
}

func TestExportDoesNotDeadlockDeleteOrStopAll(t *testing.T) {
	for _, op := range []string{"Delete", "StopAll", "Stop"} {
		for _, holder := range []string{"converter holds the lock", "export is writing"} {
			t.Run(op+"/"+holder, func(t *testing.T) {
				m, rt, _ := bigVOD(t, 20)
				g := newGate()
				m.exports.WrapWriter = g.wrap
				t.Cleanup(g.open)
				var unlock func()
				if holder == "converter holds the lock" {
					rt.mediaMu.Lock()
					var once sync.Once
					unlock = func() { once.Do(rt.mediaMu.Unlock) }
					t.Cleanup(unlock)
				}
				job, err := m.StartExport("c", fullSel)
				if err != nil {
					t.Fatal(err)
				}
				ran := atomic.Bool{}
				convDone := make(chan struct{})
				if holder == "export is writing" {
					<-g.started
					// A conversion queued behind the export. It is not in the
					// wait group here, so only the export is joined by Stop.
					go func() {
						defer close(convDone)
						_ = rt.exclusiveMedia(lifecycleContext(rt), func() error { ran.Store(true); return nil })
					}()
				} else {
					// The lock is held by someone who is not joined by Stop
					// (a conversion mid-swap); the export waits for it. Give
					// it time to be inside the wait, not still on its way.
					close(convDone)
					waitJob(t, m, job.ID, export.StateRunning)
					time.Sleep(200 * time.Millisecond)
				}
				stopped := make(chan struct{})
				go func() {
					defer close(stopped)
					switch op {
					case "Delete":
						_ = m.Delete("c", DeleteOptions{})
					case "Stop":
						_ = m.Stop("c")
					default:
						m.StopAll()
					}
				}()
				// The write in progress cannot be interrupted until its I/O
				// returns; the lock held by a converter is not the export's
				// to wait for at all.
				time.Sleep(100 * time.Millisecond)
				if holder == "export is writing" {
					select {
					case <-stopped:
						t.Fatalf("%s returned while the export was still writing: it must join the export", op)
					default:
					}
				}
				g.open()
				select {
				case <-stopped:
				case <-time.After(10 * time.Second):
					t.Fatalf("%s deadlocked", op)
				}
				j := waitJob(t, m, job.ID, export.StateCanceled, export.StateFailed, export.StateCompleted)
				// Deleting a channel cancels its exports; stopping one channel
				// by itself or the whole gateway fails the one that runs.
				want := export.StateCanceled
				if op != "Delete" {
					want = export.StateFailed
				}
				if j.State != want {
					t.Fatalf("export after %s = %s (%+v), want %s", op, j.State, j.Error, want)
				}
				if op == "StopAll" && (j.Error == nil || j.Error.Code != export.CodeGatewayRestarted) {
					t.Fatalf("export after StopAll failed with %+v, want %s", j.Error, export.CodeGatewayRestarted)
				}
				if op == "Stop" && (j.Error == nil || j.Error.Code != export.CodeChannelStopped) {
					t.Fatalf("export after Stop failed with %+v, want %s", j.Error, export.CodeChannelStopped)
				}
				select {
				case <-convDone:
				case <-time.After(10 * time.Second):
					t.Fatal("the queued conversion never gave up")
				}
				if ran.Load() {
					t.Fatal("a conversion ran against a stopped channel")
				}
				if unlock != nil {
					unlock()
				}
			})
		}
	}
}

func TestExportInspectsAgainOnceItHoldsTheMedia(t *testing.T) {
	m, rt, dataDir := bigVOD(t, 2)
	rt.mediaMu.Lock() // a conversion is rewriting the media
	job, err := m.StartExport("c", fullSel)
	if err != nil {
		rt.mediaMu.Unlock()
		t.Fatal(err)
	}
	waitJob(t, m, job.ID, export.StateRunning)
	// While it waits, a stored segment disappears. The preflight that
	// admitted the job is out of date.
	seg := exportLoc(dataDir, "c", "p00", clearReps[0]).SegmentPath(2, store.ExtFMP4)
	if err := os.Remove(seg); err != nil {
		rt.mediaMu.Unlock()
		t.Fatal(err)
	}
	rt.mediaMu.Unlock()
	j := waitJob(t, m, job.ID, export.StateFailed, export.StateCompleted)
	if j.State != export.StateFailed || j.Error == nil || j.Error.Code != export.CodeHoles || len(j.Error.Reasons) == 0 {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if l := leftovers(t, exportsOf(dataDir, "c")); len(l) != 0 {
		t.Fatalf("left %v", l)
	}
}

func TestExportCancelRemovesTheTempFileAndFrees(t *testing.T) {
	m, _, dataDir := bigVOD(t, 20)
	g := newGate()
	m.exports.WrapWriter = g.wrap
	t.Cleanup(g.open)
	job, _ := m.StartExport("c", fullSel)
	<-g.started
	if err := m.CancelExport(job.ID); err != nil {
		t.Fatal(err)
	}
	g.open()
	if j := waitJob(t, m, job.ID, export.StateCanceled, export.StateCompleted); j.State != export.StateCanceled {
		t.Fatalf("job = %+v", j)
	}
	if l := leftovers(t, exportsOf(dataDir, "c")); len(l) != 0 {
		t.Fatalf("left %v", l)
	}
	if m.exports.Busy("c") {
		t.Fatal("a cancelled export must not keep the channel busy")
	}
	if err := m.Restart(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
}

func TestExportDiskFullIsReportedAndCleaned(t *testing.T) {
	m, _, dataDir := bigVOD(t, 20)
	m.exports.WrapWriter = func(w io.Writer) io.Writer { return &enospcWriter{w: w} }
	job, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	j := waitJob(t, m, job.ID, export.StateFailed, export.StateCompleted)
	if j.State != export.StateFailed || j.Error == nil || j.Error.Code != export.CodeDiskFull {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if l := leftovers(t, exportsOf(dataDir, "c")); len(l) != 0 {
		t.Fatalf("left %v", l)
	}
	info, _ := m.Channel("c")
	if info.Status.Export == nil || info.Status.Export.Error == nil || info.Status.Export.Error.Code != export.CodeDiskFull {
		t.Fatalf("status.export = %+v", info.Status.Export)
	}
}

type enospcWriter struct {
	w io.Writer
	n int
}

func (e *enospcWriter) Write(p []byte) (int, error) {
	if e.n++; e.n > 1 {
		return 0, &os.PathError{Op: "write", Path: "export", Err: syscall.ENOSPC}
	}
	return e.w.Write(p)
}

func TestExportDiskCheckBeforeStarting(t *testing.T) {
	m, _, _ := bigVOD(t, 1)
	m.exports.FreeFunc = func() (uint64, error) { return 4 << 10, nil }
	_, err := m.StartExport("c", fullSel)
	var rej *ExportRejected
	if !errors.As(err, &rej) || !rej.DiskOnly() || rej.Preflight.Reasons[0].Code != export.CodeDiskInsufficient {
		t.Fatalf("err = %v", err)
	}
	if m.exports.Busy("c") {
		t.Fatal("a refused export must not be queued")
	}
}

func TestExportRecoverAfterCrash(t *testing.T) {
	m, _, dataDir := bigVOD(t, 20)
	g := newGate()
	m.exports.WrapWriter = g.wrap
	t.Cleanup(g.open)
	job, _ := m.StartExport("c", fullSel)
	<-g.started
	// The process "dies" here: a second manager boots over the same data.
	m2 := newTestManager(t, gocfgFor(dataDir))
	t.Cleanup(m2.StopAll)
	if err := m2.RecoverExports(); err != nil {
		t.Fatal(err)
	}
	j, ok := m2.GetExport(job.ID)
	if !ok || j.State != export.StateFailed || j.Error.Code != export.CodeGatewayRestarted {
		t.Fatalf("recovered = %+v %+v", j, j.Error)
	}
	if l := leftovers(t, exportsOf(dataDir, "c")); len(l) != 0 {
		t.Fatalf("left %v", l)
	}
	g.open()
}

func TestExportsDirectoryIsNotMedia(t *testing.T) {
	_, _, dataDir := bigVOD(t, 1)
	dir := exportsOf(dataDir, "c")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Segment-looking files under exports/ must not be read as media by the
	// VOD checkpoint (it walks periods/) or the rebuild (ScanChannel).
	if err := os.WriteFile(filepath.Join(dir, "1.m4s"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(store.PeriodsDir(dataDir, "c"), dir); err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("exports/ is under periods/: %q", rel)
	}
	periods, err := store.ScanChannel(dataDir, "c")
	if err != nil || len(periods) != 1 || periods[0].ID != "p00" {
		t.Fatalf("scan = %+v %v", periods, err)
	}
}

// A graceful gateway stop ends the running Export and the queued ones as
// failed with gateway_restarted, as Recover would after a crash, and has
// their metadata on disk and the temp file gone by the time StopAll returns.
func TestStopAllFailsExportsAsGatewayRestartedBeforeReturning(t *testing.T) {
	m, _, dataDir := bigVOD(t, 20)
	g := newGate()
	m.exports.WrapWriter = g.wrap
	t.Cleanup(g.open)
	running, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	<-g.started
	queued, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); m.StopAll() }()
	time.Sleep(50 * time.Millisecond)
	g.open()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("StopAll deadlocked")
	}
	// No waiting: everything must already be in place.
	for name, id := range map[string]string{"running": running.ID, "queued": queued.ID} {
		j, _ := m.GetExport(id)
		if j.State != export.StateFailed || j.Error == nil || j.Error.Code != export.CodeGatewayRestarted {
			t.Errorf("%s in memory = %s %+v, want failed gateway_restarted", name, j.State, j.Error)
		}
		raw, err := os.ReadFile(filepath.Join(exportsOf(dataDir, "c"), id+".json"))
		if err != nil {
			t.Errorf("%s metadata: %v", name, err)
			continue
		}
		var onDisk export.Job
		if err := json.Unmarshal(raw, &onDisk); err != nil {
			t.Errorf("%s metadata: %v", name, err)
		} else if onDisk.State != export.StateFailed || onDisk.Error == nil || onDisk.Error.Code != export.CodeGatewayRestarted {
			t.Errorf("%s on disk = %s %+v, want failed gateway_restarted", name, onDisk.State, onDisk.Error)
		}
	}
	if left := leftovers(t, exportsOf(dataDir, "c")); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
}

// A channel created under a deleted channel's ID is a different channel: it
// must not show the old one's Export as its own, though that Export stays
// listed and downloadable.
func TestRecreatedChannelDoesNotInheritADeletedChannelsExport(t *testing.T) {
	m, _, _ := bigVOD(t, 1)
	old, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, old.ID, export.StateCompleted)
	if err := m.Delete("c", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.startForTest(context.Background(), "c", Config{
		SourceURL: "http://127.0.0.1:1/manifest.mpd", Enabled: true, IsVOD: true,
	}); err != nil {
		t.Fatal(err)
	}
	if info, _ := m.Channel("c"); info.Status.Export != nil {
		t.Fatalf("status.export = %+v, want none", info.Status.Export)
	}
	if st := m.Channels()["c"].Status.Export; st != nil {
		t.Fatalf("channel list carries %+v", st)
	}
	if got := m.ListExports(""); len(got) != 1 || got[0].ID != old.ID {
		t.Fatalf("the old Export must stay listed: %+v", got)
	}
	if path, _, err := m.ExportFile(old.ID); err != nil || path == "" {
		t.Fatalf("the old Export must stay downloadable: %q %v", path, err)
	}

	// Its own Export takes over, and deleting that does not bring the old
	// one back.
	mine, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, mine.ID, export.StateCompleted)
	if info, _ := m.Channel("c"); info.Status.Export == nil || info.Status.Export.ID != mine.ID {
		t.Fatalf("status.export = %+v", info.Status.Export)
	}
	if err := m.DeleteExport(mine.ID); err != nil {
		t.Fatal(err)
	}
	if info, _ := m.Channel("c"); info.Status.Export != nil {
		t.Fatalf("status.export = %+v, want none", info.Status.Export)
	}
}

// The same holds across a gateway restart: Recover files every Export under
// its channel ID, including those of a channel deleted before the restart.
func TestRecreatedChannelDoesNotInheritAfterARestart(t *testing.T) {
	m, _, dataDir := bigVOD(t, 1)
	old, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, old.ID, export.StateCompleted)
	if err := m.Delete("c", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	m2 := newTestManager(t, gocfgFor(dataDir))
	t.Cleanup(m2.StopAll)
	if err := m2.RecoverExports(); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.startForTest(context.Background(), "c", Config{
		SourceURL: "http://127.0.0.1:1/manifest.mpd", Enabled: true, IsVOD: true,
	}); err != nil {
		t.Fatal(err)
	}
	if info, _ := m2.Channel("c"); info.Status.Export != nil {
		t.Fatalf("status.export = %+v, want none", info.Status.Export)
	}
	if _, ok := m2.GetExport(old.ID); !ok {
		t.Fatal("the old Export must stay")
	}
}

// Deleted, re-created under the same ID, then the gateway restarts: Recover
// finds the channel configured again, so only a marker stored with the old
// Export tells it that it belongs to the channel that was deleted.
func TestRecreatedChannelDoesNotInheritAfterRecreateAndRestart(t *testing.T) {
	m, _, dataDir := bigVOD(t, 1)
	old, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, m, old.ID, export.StateCompleted)
	if err := m.Delete("c", DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg := Config{SourceURL: "http://127.0.0.1:1/manifest.mpd", Enabled: true, IsVOD: true}
	// The restarted gateway's store holds the re-created channel.
	m2 := newTestManager(t, gocfgFor(dataDir))
	t.Cleanup(m2.StopAll)
	if err := m2.store.Put("c", cfg); err != nil {
		t.Fatal(err)
	}
	if err := m2.RecoverExports(); err != nil {
		t.Fatal(err)
	}
	if !m2.HasChannel("c") {
		t.Fatal("the re-created channel must be configured after the restart")
	}
	if info, _ := m2.Channel("c"); info.Status.Export != nil {
		t.Fatalf("status.export = %+v, want none", info.Status.Export)
	}
	if got := m2.ListExports(""); len(got) != 1 || got[0].ID != old.ID {
		t.Fatalf("the old Export must stay listed: %+v", got)
	}
	if path, _, err := m2.ExportFile(old.ID); err != nil || path == "" {
		t.Fatalf("the old Export must stay downloadable: %q %v", path, err)
	}
}

// Deleting a channel whose Export is running ends the Export and then marks
// it as the deleted channel's. The two must not overwrite each other, or a
// channel created under that ID after a restart inherits the Export.
func TestDeleteWhileExportRunningKeepsTheOrphanMarkAfterRestart(t *testing.T) {
	m, _, dataDir := bigVOD(t, 20)
	g := newGate()
	m.exports.WrapWriter = g.wrap
	t.Cleanup(g.open)
	job, err := m.StartExport("c", fullSel)
	if err != nil {
		t.Fatal(err)
	}
	<-g.started
	deleted := make(chan error, 1)
	go func() { deleted <- m.Delete("c", DeleteOptions{}) }()
	time.Sleep(20 * time.Millisecond)
	g.open()
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	ended := waitJob(t, m, job.ID, export.StateCanceled, export.StateFailed, export.StateCompleted)
	if !ended.Orphaned {
		t.Fatalf("in memory %s orphaned=false", ended.State)
	}
	m.exports.Close() // the metadata is final once the worker is done
	m2 := newTestManager(t, gocfgFor(dataDir))
	t.Cleanup(m2.StopAll)
	if err := m2.store.Put("c", Config{SourceURL: "http://127.0.0.1:1/manifest.mpd", Enabled: true, IsVOD: true}); err != nil {
		t.Fatal(err)
	}
	if err := m2.RecoverExports(); err != nil {
		t.Fatal(err)
	}
	if info, _ := m2.Channel("c"); info.Status.Export != nil {
		t.Fatalf("after a restart status.export = %+v, want none", info.Status.Export)
	}
}

// An Export that starts while StopAll is taking the channels down belongs to
// the gateway stopping: it must end as gateway_restarted, not as
// channel_not_running because its runtime was already gone. A reader holding
// m.mu while StopAll waits for the write lock parks the queued Export's
// runtime lookup behind StopAll, so it runs just after StopAll has emptied
// the map.
func TestStopAllFailsAnExportStartingMidStopAsGatewayRestarted(t *testing.T) {
	for i := 0; i < 8; i++ {
		m, _, _ := bigVOD(t, 1)
		g := newGate()
		m.exports.WrapWriter = g.wrap
		t.Cleanup(g.open)
		if _, err := m.StartExport("c", fullSel); err != nil {
			t.Fatal(err)
		}
		<-g.started
		next, err := m.StartExport("c", fullSel)
		if err != nil {
			t.Fatal(err)
		}
		m.mu.RLock()
		stopped := make(chan struct{})
		go func() { defer close(stopped); m.StopAll() }()
		time.Sleep(20 * time.Millisecond) // StopAll now waits for the write lock
		g.open()                          // the running Export ends; the queued one starts
		time.Sleep(100 * time.Millisecond)
		m.mu.RUnlock()
		<-stopped
		j, _ := m.GetExport(next.ID)
		if j.State != export.StateFailed || j.Error == nil || j.Error.Code != export.CodeGatewayRestarted {
			t.Fatalf("round %d: %s %+v, want failed gateway_restarted", i, j.State, j.Error)
		}
	}
}
