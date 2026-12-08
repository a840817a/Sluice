package export

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
)

// bigChannel stores n copies of the clear fixture as Periods, enough that
// the file is larger than the writer's buffer and so is written in pieces.
func bigChannel(t *testing.T, n int) (string, func() View) {
	t.Helper()
	dir := t.TempDir()
	for i := 0; i < n; i++ {
		seed(t, dir, "c", fmt.Sprintf("p%02d", i), "clear", videoRep, audioRep)
	}
	v := vodView(t, dir, "c")
	return dir, func() View { return v }
}

// gate blocks the first write of a file until released.
type gate struct {
	w       io.Writer
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate { return &gate{started: make(chan struct{}), release: make(chan struct{})} }

func (g *gate) open() {
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

func (g *gate) wrap(w io.Writer) io.Writer { g.w = w; return g }

func (g *gate) Write(p []byte) (int, error) {
	g.once.Do(func() { close(g.started); <-g.release })
	return g.w.Write(p)
}

func exportsDir(dir string) string { return filepath.Join(dir, "c", "exports") }

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestWriteCompletesWithTheFileAndItsMetadata(t *testing.T) {
	dir, view := bigChannel(t, 3)
	r := directRunner(t, dir, view)
	job, err := r.enqueue("c", sel("v", "a"), 1)
	if err != nil {
		t.Fatal(err)
	}
	j := waitDone(t, r, job.ID)
	if j.State != StateCompleted || j.SizeBytes == 0 {
		t.Fatalf("job = %+v", j)
	}
	path, _, err := r.File(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != j.SizeBytes || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v size %d (job says %d) mode %v", err, fi.Size(), j.SizeBytes, fi.Mode())
	}
	if names := listDir(t, exportsDir(dir)); len(names) != 2 {
		t.Fatalf("exports/ = %v, want the .mp4 and the .json only", names)
	}
	var onDisk Job
	raw, _ := os.ReadFile(filepath.Join(exportsDir(dir), job.ID+".json"))
	if err := json.Unmarshal(raw, &onDisk); err != nil || onDisk.State != StateCompleted || onDisk.Progress != nil {
		t.Fatalf("stored metadata = %s (%v)", raw, err)
	}
	data, _ := os.ReadFile(path)
	f, err := mp4muxtest.Read(data)
	if err != nil || len(f.Tracks) != 2 {
		t.Fatalf("output: %v tracks %d", err, len(f.Tracks))
	}
}

func TestRunnerRunsOneAtATimeInOrder(t *testing.T) {
	var running, peak atomic.Int32
	var mu sync.Mutex
	var order []string
	release := make(chan struct{})
	r := NewRunner(t.TempDir(), func(ctx context.Context, job Job, _ func(context.Context, View) error) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		mu.Lock()
		order = append(order, job.ID)
		mu.Unlock()
		select {
		case <-release:
		case <-ctx.Done():
		}
		return &FailError{Failure{Code: "done"}}
	})
	t.Cleanup(r.Close)
	var ids []string
	for i := 0; i < 4; i++ {
		j, err := r.enqueue("c", sel("v"), 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	if !r.Busy("c") || r.Busy("other") {
		t.Fatal("Busy must say whether the channel has an active export")
	}
	waitState(t, r, ids[0], StateRunning)
	for _, id := range ids[1:] {
		if j, _ := r.Get(id); j.State != StateQueued {
			t.Fatalf("%s is %s while the first still runs", id, j.State)
		}
	}
	close(release)
	for _, id := range ids {
		waitDone(t, r, id)
	}
	if peak.Load() != 1 {
		t.Fatalf("%d exports ran at once", peak.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	for i, id := range ids {
		if order[i] != id {
			t.Fatalf("ran %v, want FIFO %v", order, ids)
		}
	}
	if r.Busy("c") {
		t.Fatal("nothing is active any more")
	}
}

func TestCancelRunningRemovesTheTempFile(t *testing.T) {
	dir, view := bigChannel(t, 20)
	r := directRunner(t, dir, view)
	g := newGate()
	t.Cleanup(g.open) // runs before the runner closes, so a failing test cannot hang
	r.WrapWriter = g.wrap
	job, _ := r.enqueue("c", sel("v", "a"), 1)
	<-g.started
	tmp := filepath.Join(exportsDir(dir), job.ID+".mp4.tmp")
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("a running export writes a temp file: %v", err)
	}
	if err := r.Cancel(job.ID); err != nil {
		t.Fatal(err)
	}
	g.open()
	j := waitDone(t, r, job.ID)
	if j.State != StateCanceled {
		t.Fatalf("state = %s (%+v)", j.State, j.Error)
	}
	if names := listDir(t, exportsDir(dir)); len(names) != 1 || !strings.HasSuffix(names[0], ".json") {
		t.Fatalf("exports/ = %v, want the metadata only", names)
	}
	if err := r.Cancel(job.ID); err != ErrNotActive {
		t.Fatalf("cancelling an ended export = %v", err)
	}
	if err := r.Cancel("nope"); err != ErrNotFound {
		t.Fatalf("cancelling an unknown export = %v", err)
	}
}

func TestCancelQueuedNeverRuns(t *testing.T) {
	dir, view := bigChannel(t, 20)
	r := directRunner(t, dir, view)
	g := newGate()
	t.Cleanup(g.open) // runs before the runner closes, so a failing test cannot hang
	r.WrapWriter = g.wrap
	first, _ := r.enqueue("c", sel("v", "a"), 1)
	second, _ := r.enqueue("c", sel("v", "a"), 1)
	<-g.started
	if err := r.Cancel(second.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := r.Get(second.ID); j.State != StateCanceled {
		t.Fatalf("queued job cancelled = %s", j.State)
	}
	g.open()
	if j := waitDone(t, r, first.ID); j.State != StateCompleted {
		t.Fatalf("first = %+v", j)
	}
	if j, _ := r.Get(second.ID); j.StartedAt != nil {
		t.Fatal("a cancelled queued job started")
	}
}

// failAfter fails every write once n bytes went through.
type failAfter struct {
	w   io.Writer
	n   int
	err error
}

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, f.err
	}
	f.n -= len(p)
	return f.w.Write(p)
}

func TestDiskFullMidWriteRemovesTheTempFile(t *testing.T) {
	dir, view := bigChannel(t, 20)
	r := directRunner(t, dir, view)
	r.WrapWriter = func(w io.Writer) io.Writer {
		return &failAfter{w: w, n: 1, err: &os.PathError{Op: "write", Err: syscall.ENOSPC}}
	}
	job, _ := r.enqueue("c", sel("v", "a"), 1)
	j := waitDone(t, r, job.ID)
	if j.State != StateFailed || j.Error == nil || j.Error.Code != CodeDiskFull {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if names := listDir(t, exportsDir(dir)); len(names) != 1 || !strings.HasSuffix(names[0], ".json") {
		t.Fatalf("exports/ = %v, want the metadata only", names)
	}
}

func TestExactSizeIsCheckedAgainstTheDiskBeforeWriting(t *testing.T) {
	dir, view := bigChannel(t, 3)
	r := directRunner(t, dir, view)
	// The estimate passes (the view knows nothing about the disk), but the
	// exact size does not fit what the runner finds free.
	r.FreeFunc = func() (uint64, error) { return 1 << 20, nil }
	job, _ := r.enqueue("c", sel("v", "a"), 1)
	j := waitDone(t, r, job.ID)
	if j.State != StateFailed || j.Error.Code != CodeDiskInsufficient {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	for _, n := range listDir(t, exportsDir(dir)) {
		if strings.HasSuffix(n, ".mp4") || strings.HasSuffix(n, ".tmp") {
			t.Fatalf("left %s behind", n)
		}
	}
}

func TestMuxErrorsFailTheJobWithTheirCode(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	seed(t, dir, "c", "q", "clear", videoRep, audioRep)
	// Both Periods look alike to Inspect's probe, which only plans the first
	// segment of each init; break the second Period's later segment so the
	// full plan fails instead.
	v := vodView(t, dir, "c")
	r := directRunner(t, dir, func() View { return v })
	os.WriteFile(loc(dir, "c", "q", videoRep).SegmentPath(2, ".m4s"), []byte("not an mp4 segment"), 0o644)
	job, _ := r.enqueue("c", sel("v", "a"), 1)
	j := waitDone(t, r, job.ID)
	if j.State != StateFailed || j.Error == nil || j.Error.Code != CodeMalformedMedia {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	for _, n := range listDir(t, exportsDir(dir)) {
		if !strings.HasSuffix(n, ".json") {
			t.Fatalf("left %s behind", n)
		}
	}
}

func TestRecoverSweepsWhatACrashLeft(t *testing.T) {
	dir := t.TempDir()
	r := NewRunner(dir, func(context.Context, Job, func(context.Context, View) error) error { return nil })
	t.Cleanup(r.Close)
	write := func(channel string, j Job, withFile bool) {
		t.Helper()
		j.ChannelID = channel
		if err := r.cat.persist(j); err != nil {
			t.Fatal(err)
		}
		if withFile {
			os.WriteFile(r.cat.filePath(j), []byte("mp4"), 0o600)
		}
	}
	// "gone" is a deleted channel: nothing in the channel store knows it.
	mk := func(id, state string) Job {
		return Job{ID: id, State: state, Selection: sel("v"), CreatedAt: time.Now()}
	}
	const (
		queued    = "00000000-0000-4000-8000-000000000001"
		running   = "00000000-0000-4000-8000-000000000002"
		okFile    = "00000000-0000-4000-8000-000000000003"
		noFile    = "00000000-0000-4000-8000-000000000004"
		goneDone  = "00000000-0000-4000-8000-000000000005"
		goneBusy  = "00000000-0000-4000-8000-000000000006"
		failedOld = "00000000-0000-4000-8000-000000000007"
	)
	write("c", mk(queued, StateQueued), false)
	write("c", mk(running, StateRunning), true) // renamed, metadata not yet completed
	write("c", mk(okFile, StateCompleted), true)
	write("c", mk(noFile, StateCompleted), false)
	write("c", mk(failedOld, StateFailed), false)
	write("gone", mk(goneDone, StateCompleted), true)
	write("gone", mk(goneBusy, StateRunning), true)
	for _, stray := range []string{
		filepath.Join(dir, "c", "exports", running+".mp4.tmp"),
		filepath.Join(dir, "c", "exports", ".tmp-12345"),
		filepath.Join(dir, "gone", "exports", goneBusy+".mp4.tmp"),
	} {
		os.WriteFile(stray, []byte("partial"), 0o600)
	}

	if err := r.Recover(nil); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{ // id → state, code
		queued: {StateFailed, CodeGatewayRestarted}, running: {StateFailed, CodeGatewayRestarted},
		okFile: {StateCompleted, ""}, noFile: {StateFailed, CodeFileMissing},
		goneDone: {StateCompleted, ""}, goneBusy: {StateFailed, CodeGatewayRestarted},
		failedOld: {StateFailed, ""},
	}
	for id, w := range want {
		j, ok := r.Get(id)
		code := ""
		if j.Error != nil {
			code = j.Error.Code
		}
		if !ok || j.State != w[0] || code != w[1] {
			t.Errorf("%s = %s/%s, want %v", id, j.State, code, w)
		}
	}
	has := func(channel, name string) bool {
		_, err := os.Stat(filepath.Join(dir, channel, "exports", name))
		return err == nil
	}
	for _, gone := range []struct{ ch, name string }{
		{"c", running + ".mp4"}, {"c", running + ".mp4.tmp"}, {"c", ".tmp-12345"},
		{"gone", goneBusy + ".mp4"}, {"gone", goneBusy + ".mp4.tmp"},
	} {
		if has(gone.ch, gone.name) {
			t.Errorf("%s/%s survived recovery", gone.ch, gone.name)
		}
	}
	for _, kept := range []struct{ ch, name string }{{"c", okFile + ".mp4"}, {"gone", goneDone + ".mp4"}} {
		if !has(kept.ch, kept.name) {
			t.Errorf("%s/%s was removed", kept.ch, kept.name)
		}
	}
	if r.Busy("c") || r.Busy("gone") {
		t.Fatal("nothing may be active after recovery")
	}
	// The corrected state is what a second boot reads.
	r2 := NewRunner(dir, nil)
	t.Cleanup(r2.Close)
	if err := r2.Recover(nil); err != nil {
		t.Fatal(err)
	}
	if j, _ := r2.Get(running); j.State != StateFailed || j.Error.Code != CodeGatewayRestarted {
		t.Fatalf("persisted = %+v", j)
	}
	// An Export of a deleted channel is still downloadable by ID.
	if _, _, err := r2.File(goneDone); err != nil {
		t.Fatal(err)
	}
}

// File finds a completed Export's file gone: the Export is stored as failed
// with file_missing, which is also what the next boot reads.
func TestFileStoresAnExportWhoseFileIsGoneAsFailed(t *testing.T) {
	dir, view := bigChannel(t, 3)
	r := directRunner(t, dir, view)
	job, err := r.enqueue("c", sel("v", "a"), 1)
	if err != nil {
		t.Fatal(err)
	}
	done := waitDone(t, r, job.ID)
	path, _, err := r.File(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if j, _ := r.Get(job.ID); j.State != StateCompleted {
		t.Fatalf("a download with the file there changed the job: %+v", j)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if p, j, err := r.File(job.ID); err != ErrFileMissing || p != "" || j.State != "" {
		t.Fatalf("File = %q, %+v, %v; want ErrFileMissing and no job", p, j, err)
	}
	// It ended when its file was found gone, not when it was written.
	gone := func(j Job) bool {
		return j.State == StateFailed && j.Error != nil && j.Error.Code == CodeFileMissing &&
			j.FinishedAt != nil && j.FinishedAt.After(*done.FinishedAt)
	}
	if j, _ := r.Get(job.ID); !gone(j) {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if _, j, err := r.File(job.ID); err != ErrNoFile || !gone(j) {
		t.Fatalf("second File = %+v, %v; want ErrNoFile with the failed job", j, err)
	}
	var onDisk Job
	raw, _ := os.ReadFile(filepath.Join(exportsDir(dir), job.ID+".json"))
	if err := json.Unmarshal(raw, &onDisk); err != nil || !gone(onDisk) {
		t.Fatalf("metadata on disk = %s (%v)", raw, err)
	}
	live, _ := r.Get(job.ID)
	if !onDisk.FinishedAt.Equal(*live.FinishedAt) {
		t.Fatalf("finished_at on disk %v, in memory %v", onDisk.FinishedAt, live.FinishedAt)
	}
	if err := r.Delete(job.ID); err != nil {
		t.Fatal(err)
	}
	if names := listDir(t, exportsDir(dir)); len(names) != 0 {
		t.Fatalf("exports/ after delete = %v", names)
	}
}

// Only a file that is not there makes the Export failed. One File cannot
// look at (here a symlink to itself, which no stat resolves) may be back
// later, so the Export stays completed and the caller meets the trouble
// when it opens the path.
func TestFileLeavesAnExportItCannotLookAtCompleted(t *testing.T) {
	dir, view := bigChannel(t, 3)
	r := directRunner(t, dir, view)
	job, err := r.enqueue("c", sel("v", "a"), 1)
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, r, job.ID)
	path, _, err := r.File(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, path); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if _, err := os.Stat(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Skipf("stat of a symlink to itself = %v, want an error other than not-exist", err)
	}

	p, j, err := r.File(job.ID)
	if err != nil || p != path || j.State != StateCompleted {
		t.Fatalf("File = %q, %+v, %v; want the path of the completed job", p, j, err)
	}
	if j, _ := r.Get(job.ID); j.State != StateCompleted || j.Error != nil {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	var onDisk Job
	raw, _ := os.ReadFile(filepath.Join(exportsDir(dir), job.ID+".json"))
	if err := json.Unmarshal(raw, &onDisk); err != nil || onDisk.State != StateCompleted {
		t.Fatalf("metadata on disk = %s (%v)", raw, err)
	}
}

func TestLatestIsStickyAndDeleteRefusesActive(t *testing.T) {
	dir, view := bigChannel(t, 20)
	r := directRunner(t, dir, view)
	g := newGate()
	t.Cleanup(g.open) // runs before the runner closes, so a failing test cannot hang
	r.WrapWriter = g.wrap
	job, _ := r.enqueue("c", sel("v", "a"), 1)
	<-g.started
	if err := r.Delete(job.ID); err != ErrActive {
		t.Fatalf("delete while running = %v", err)
	}
	if j, _ := r.Latest("c"); j.State != StateRunning || j.Progress == nil || j.Progress.TotalBytes == 0 {
		t.Fatalf("latest while running = %+v", j)
	}
	g.open()
	waitDone(t, r, job.ID)
	if j, ok := r.Latest("c"); !ok || j.State != StateCompleted || j.ID != job.ID {
		t.Fatalf("a finished export must stay the latest: %+v", j)
	}
	if err := r.Delete(job.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Latest("c"); ok {
		t.Fatal("latest after delete")
	}
	if names := listDir(t, exportsDir(dir)); len(names) != 0 {
		t.Fatalf("exports/ = %v", names)
	}
}

func TestIDsAreValidated(t *testing.T) {
	for id, want := range map[string]bool{
		"00000000-0000-4000-8000-000000000001": true,
		"../../etc/passwd":                     false,
		"":                                     false,
		"00000000-0000-4000-8000-00000000000G": false,
	} {
		if ValidID(id) != want {
			t.Errorf("ValidID(%q) = %v", id, !want)
		}
	}
	if got := SafeFilename(`..\a b/"c".mp4`); strings.ContainsAny(got, `\/" `) || got == "" {
		t.Errorf("SafeFilename = %q", got)
	}
}

// Deleting a channel cancels its running Export, joins the hold and then
// detaches. The hold's join fires before the runner stores the canceled
// state, so Detach lands in that window: the orphan mark must survive the
// state change, in memory and in the metadata a restart reads.
func TestDetachDuringFinishKeepsTheOrphanMark(t *testing.T) {
	for i := 0; i < 10; i++ {
		dir := t.TempDir()
		returned := make(chan struct{}, 1)
		r := NewRunner(dir, func(ctx context.Context, _ Job, _ func(context.Context, View) error) error {
			<-ctx.Done()
			returned <- struct{}{} // like rt.wg.Done before run() finishes
			return ctx.Err()
		})
		if err := r.Recover(nil); err != nil {
			t.Fatal(err)
		}
		j, err := r.enqueue("c", Selection{VideoRep: "v"}, 0)
		if err != nil {
			t.Fatal(err)
		}
		for g, _ := r.Get(j.ID); g.State != StateRunning; g, _ = r.Get(j.ID) {
			time.Sleep(time.Millisecond)
		}
		r.CancelChannel("c")
		<-returned
		if err := r.Detach("c"); err != nil {
			t.Fatal(err)
		}
		for g, _ := r.Get(j.ID); g.Active() || g.FinishedAt == nil; g, _ = r.Get(j.ID) {
			time.Sleep(time.Millisecond)
		}
		r.Close()
		g, _ := r.Get(j.ID)
		if g.State != StateCanceled || !g.Orphaned {
			t.Fatalf("round %d: in memory state=%s orphaned=%v, want canceled and orphaned", i, g.State, g.Orphaned)
		}
		raw, err := os.ReadFile(r.cat.metaPath(g))
		if err != nil {
			t.Fatal(err)
		}
		var d Job
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		if d.State != StateCanceled || !d.Orphaned {
			t.Fatalf("round %d: on disk state=%s orphaned=%v, want canceled and orphaned", i, d.State, d.Orphaned)
		}
	}
}

func TestMalformedSegmentFailsAsMalformedMedia(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	// Inspect probes the first segment only, so the job gets as far as the
	// plan, which reads segment 2.
	patchFile(t, loc(dir, "c", "p", videoRep).SegmentPath(2, ".m4s"), "moof", "mooX")
	j, _ := runExport(t, dir, vodView(t, dir, "c"), sel("v", "a"))
	if j.State != StateFailed || j.Error == nil || j.Error.Code != CodeMalformedMedia {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
}

// A media failure mp4mux reports as a plain error (here a gap between
// segments wider than a sample duration can hold) is the media's fault, not
// the disk's: it must not reach the operator as io_error.
func TestUntypedMuxMediaFailureIsMalformedMedia(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	// Move segment 2's tfdt 2^33 ticks ahead: a gap no sample can span.
	path := loc(dir, "c", "p", videoRep).SegmentPath(2, ".m4s")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(b, []byte("tfdt"))
	if i < 0 || b[i+4] != 1 {
		t.Fatalf("want a version 1 tfdt, got index %d", i)
	}
	binary.BigEndian.PutUint64(b[i+8:], 1<<33)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	j, _ := runExport(t, dir, vodView(t, dir, "c"), sel("v", "a"))
	if j.State != StateFailed || j.Error == nil || j.Error.Code != CodeMalformedMedia {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
}

func TestClassify(t *testing.T) {
	disk := &os.PathError{Op: "read", Path: "seg-2.m4s", Err: syscall.EIO}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"wrapped read error", fmt.Errorf("track 0 segment 2: %w", disk), CodeIO},
		{"plain error", errors.New("boom"), CodeIO},
		{"disk full", fmt.Errorf("write: %w", syscall.ENOSPC), CodeDiskFull},
		{"malformed", fmt.Errorf("plan: %w", mp4mux.ErrMalformed), CodeMalformedMedia},
		{"typed", &mp4mux.Error{Code: mp4mux.CodeTimelineRegression, Detail: "x"}, CodeTimelineRegression},
		{"typed codec change", &mp4mux.Error{Code: mp4mux.CodeCodecParamsDiffer, Detail: "x"}, CodeCodecParamsDiffer},
		// A code export does not know is still the media's, and is reported
		// as a code the admin UI has a text for.
		{"typed unknown", &mp4mux.Error{Code: "some_new_code", Detail: "x"}, CodeMalformedMedia},
		{"internal", fmt.Errorf("plan: %w", mp4mux.ErrInternal), CodeInternal},
	}
	for _, tc := range tests {
		if got := classify(tc.err).Code; got != tc.want {
			t.Errorf("%s: code %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Start inspects the view the caller had; the job inspects again the view
// the hold gives it, and fails with that view's reasons.
func TestJobFailsWithTheReasonsOfTheHeldView(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	v := vodView(t, dir, "c")
	held := v
	held.VOD = false
	r := NewRunner(dir, func(ctx context.Context, _ Job, run func(context.Context, View) error) error {
		return run(ctx, held)
	})
	t.Cleanup(r.Close)
	job, err := r.Start("c", v, sel("v", "a"))
	if err != nil {
		t.Fatal(err)
	}
	j := waitDone(t, r, job.ID)
	if j.State != StateFailed || j.Error == nil || j.Error.Code != CodeNotVOD || len(j.Error.Reasons) == 0 || j.Error.Reasons[0].Code != CodeNotVOD {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
}

func TestStartRefusesWhenOnlyTheDiskIsShort(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, "c", "p", "clear", videoRep, audioRep)
	v := vodView(t, dir, "c")
	v.Free = func() (uint64, error) { return 1024, nil }
	r := directRunner(t, dir, func() View { return v })
	_, err := r.Start("c", v, sel("v", "a"))
	var rej *RejectedError
	if !errors.As(err, &rej) || !rej.DiskOnly() || rej.Preflight.Reasons[0].Code != CodeDiskInsufficient {
		t.Fatalf("err = %v", err)
	}
	if r.Busy("c") {
		t.Fatal("a refused export must not be queued")
	}
}
