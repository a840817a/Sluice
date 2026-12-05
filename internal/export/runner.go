package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/errkind"
	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/store"
)

var (
	// ErrNotFound: no such Export.
	ErrNotFound = errkind.New(errkind.NotFound, "export_not_found", "export not found")
	// ErrActive: the Export is queued or running.
	ErrActive = errkind.New(errkind.Conflict, "export_running", "export is queued or running")
	// ErrNotActive: the Export already ended.
	ErrNotActive = errkind.New(errkind.Conflict, "export_not_active", "export is not queued or running")
	// ErrNoFile: the Export has no file to download.
	ErrNoFile = errkind.New(errkind.Conflict, "export_no_file", "export has no file")
	// ErrClosed: the runner was closed.
	ErrClosed = errkind.New(errkind.Unavailable, "export_runner_closed", "export runner is closed")
)

// FailError fails a job with a stable code.
type FailError struct{ Failure }

func (e *FailError) Error() string { return e.Code + ": " + e.Detail }

// RejectedError is returned by Start when the selection cannot be exported.
// Preflight holds the reasons.
type RejectedError struct{ Preflight Preflight }

func (e *RejectedError) Error() string {
	return "export refused: " + FormatReasons(e.Preflight.Reasons)
}

// DiskOnly reports whether the only reason is the lack of disk space.
func (e *RejectedError) DiskOnly() bool {
	rs := e.Preflight.Reasons
	if len(rs) == 0 {
		return false
	}
	for _, r := range rs {
		if r.Code != CodeDiskInsufficient {
			return false
		}
	}
	return true
}

// Hold is the channel's side of running a job: it finds job's channel,
// holds it still (its media unchanged, the channel kept from stopping
// underneath) and calls run with a View of it, returning what run returns.
// The context run gets ends when ctx ends or the channel stops. Hold must
// return once ctx ends.
type Hold func(ctx context.Context, job Job, run func(ctx context.Context, v View) error) error

type entry struct {
	job      Job // guarded by Runner.mu
	done     atomic.Int64
	total    atomic.Int64
	cancel   context.CancelFunc
	canceled bool
	finished bool // write stored the completed state
}

// Runner queues Exports and runs them one at a time, in order.
type Runner struct {
	dataDir string
	hold    Hold

	// FreeFunc returns the free bytes of the data directory. Tests replace it.
	FreeFunc func() (uint64, error)
	// WrapWriter, when set, wraps the temp file's writer. Tests inject write
	// failures with it.
	WrapWriter func(io.Writer) io.Writer

	// persistMu serializes metadata writes. Every writer takes its snapshot
	// of the Job inside it, so the last write to disk reflects every state
	// change and orphan mark made before it. Lock order: persistMu, then mu;
	// mu is never held across a write.
	persistMu sync.Mutex

	mu     sync.Mutex
	jobs   map[string]*entry
	queue  []*entry
	latest map[string]*entry
	closed bool

	rootCtx context.Context
	stop    context.CancelFunc
	wake    chan struct{}
	start   sync.Once
	wg      sync.WaitGroup
}

// NewRunner creates a Runner over the data directory. Call Recover before
// the first Start.
func NewRunner(dataDir string, hold Hold) *Runner {
	ctx, stop := context.WithCancel(context.Background())
	r := &Runner{
		dataDir: dataDir, hold: hold,
		jobs: map[string]*entry{}, latest: map[string]*entry{},
		rootCtx: ctx, stop: stop, wake: make(chan struct{}, 1),
	}
	r.FreeFunc = func() (uint64, error) { return store.FreeBytes(dataDir) }
	return r
}

// Free returns the free bytes of the data directory, or an error when that
// cannot be known.
func (r *Runner) Free() (uint64, error) { return r.FreeFunc() }

// DirName is the directory inside a channel's directory that holds its
// Exports.
const DirName = "exports"

func (r *Runner) dir(channelID string) string {
	return filepath.Join(store.ChannelDir(r.dataDir, channelID), DirName)
}

func (r *Runner) metaPath(j Job) string { return filepath.Join(r.dir(j.ChannelID), j.ID+".json") }
func (r *Runner) filePath(j Job) string { return filepath.Join(r.dir(j.ChannelID), j.ID+".mp4") }
func (r *Runner) tempPath(j Job) string { return r.filePath(j) + ".tmp" }
func (r *Runner) persist(j Job) error {
	j.Progress = nil
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return store.WriteDurable(r.metaPath(j), data, 0o600)
}

var filenameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// SafeFilename makes s usable as the name in a Content-Disposition header.
func SafeFilename(s string) string {
	s = strings.Trim(filenameUnsafe.ReplaceAllString(s, "_"), "._")
	if s == "" {
		s = "export"
	}
	if len(s) > 100 {
		s = s[:100]
	}
	return s
}

// ValidID reports whether id has the shape of a job ID, which is also what
// keeps it from naming a path.
func ValidID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u.String() == id
}

// Start queues an Export of sel from channelID, which v describes, or
// returns a *RejectedError when Inspect refuses it. The job inspects again
// once it holds the channel.
func (r *Runner) Start(channelID string, v View, sel Selection) (Job, error) {
	p := Inspect(v, sel)
	if !p.Eligible {
		return Job{}, &RejectedError{Preflight: p}
	}
	return r.enqueue(channelID, p.Selection, p.EstimatedBytes)
}

// enqueue adds a job for channelID and wakes the worker.
func (r *Runner) enqueue(channelID string, sel Selection, estimated int64) (Job, error) {
	id := uuid.New().String()
	j := Job{
		ID: id, ChannelID: channelID, State: StateQueued, Selection: sel,
		Filename:       SafeFilename(channelID) + "-" + id[:8] + ".mp4",
		EstimatedBytes: estimated, CreatedAt: time.Now().UTC(),
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return Job{}, ErrClosed
	}
	r.mu.Unlock()
	if err := r.persist(j); err != nil {
		return Job{}, fmt.Errorf("write export metadata: %w", err)
	}
	e := &entry{job: j}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		os.Remove(r.metaPath(j))
		return Job{}, ErrClosed
	}
	r.jobs[id] = e
	r.queue = append(r.queue, e)
	r.latest[channelID] = e
	r.mu.Unlock()
	r.start.Do(func() { r.wg.Add(1); go r.worker() })
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return j, nil
}

func (r *Runner) worker() {
	defer r.wg.Done()
	for {
		e := r.next()
		if e == nil {
			return
		}
		r.run(e)
	}
}

func (r *Runner) next() *entry {
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil
		}
		if len(r.queue) > 0 {
			e := r.queue[0]
			r.queue = r.queue[1:]
			r.mu.Unlock()
			return e
		}
		r.mu.Unlock()
		select {
		case <-r.wake:
		case <-r.rootCtx.Done():
			return nil
		}
	}
}

func (r *Runner) run(e *entry) {
	ctx, cancel := context.WithCancel(r.rootCtx)
	defer cancel()
	now := time.Now().UTC()
	r.mu.Lock()
	e.job.State, e.job.StartedAt = StateRunning, &now
	e.cancel = cancel
	j := e.job
	if e.canceled {
		cancel() // cancelled between leaving the queue and starting
	}
	r.mu.Unlock()
	if err := r.persistEntry(e); err != nil {
		r.finish(e, StateFailed, 0, &Failure{Code: CodeIO, Detail: "write export metadata: " + err.Error()})
		return
	}

	// With the channel held still: its mode may have changed while the job
	// waited, and its stored media may have changed under a conversion.
	err := r.hold(ctx, j, func(ctx context.Context, v View) error {
		p := Inspect(v, j.Selection)
		if !p.Eligible {
			first := p.Reasons[0]
			return &FailError{Failure{Code: first.Code, Detail: first.Detail, Reasons: p.Reasons}}
		}
		return r.write(ctx, e, p)
	})

	r.mu.Lock()
	canceled, finished := e.canceled, e.finished
	r.mu.Unlock()
	switch {
	case finished && err == nil:
		return
	case canceled:
		r.finish(e, StateCanceled, 0, nil)
	case r.rootCtx.Err() != nil:
		// Shutting down (Close): it ends as a crash would have left it.
		r.finish(e, StateFailed, 0, &Failure{Code: CodeGatewayRestarted, Detail: "the gateway stopped while this export ran"})
	case err == nil:
		r.finish(e, StateFailed, 0, &Failure{Code: CodeInternal, Detail: "the export ended without a file"})
	default:
		r.finish(e, StateFailed, 0, classify(err))
	}
}

func classify(err error) *Failure {
	var fe *FailError
	var me *mp4mux.Error
	switch {
	case errors.As(err, &fe):
		f := fe.Failure
		return &f
	case errors.Is(err, cenc.ErrMissingKey):
		// A KID only a segment's own sample groups name; the message lists
		// KIDs and never a key.
		return &Failure{Code: CodeMissingKey, Detail: err.Error()}
	case errors.Is(err, syscall.ENOSPC):
		return &Failure{Code: CodeDiskFull, Detail: "the disk filled up while writing the file"}
	case errors.As(err, &me):
		return &Failure{Code: muxCode(me.Code), Detail: me.Detail}
	case errors.Is(err, mp4mux.ErrMalformed):
		return &Failure{Code: CodeMalformedMedia, Detail: err.Error()}
	case errors.Is(err, mp4mux.ErrInternal):
		return &Failure{Code: CodeInternal, Detail: err.Error()}
	case errors.Is(err, context.Canceled):
		return &Failure{Code: CodeChannelStopped, Detail: "the channel stopped while this export ran"}
	}
	return &Failure{Code: CodeIO, Detail: err.Error()}
}

// muxCode names an mp4mux code as a failure code. Every code mp4mux has
// is a fault of the media; one this switch does not know yet still is.
func muxCode(code string) string {
	switch code {
	case mp4mux.CodeTimelineRegression:
		return CodeTimelineRegression
	case mp4mux.CodeCodecParamsDiffer:
		return CodeCodecParamsDiffer
	}
	return CodeMalformedMedia
}

// finish stores a terminal state, in memory and on disk. size is the file's.
func (r *Runner) finish(e *entry, state string, size int64, f *Failure) {
	now := time.Now().UTC()
	apply := func(j *Job) {
		j.State, j.FinishedAt, j.Error = state, &now, f
		if size > 0 {
			j.SizeBytes = size
		}
	}
	// Stored before it is visible, so anyone who sees the state can rely on
	// the metadata (and so on the temp file of its write being gone).
	if err := r.commit(e, apply); err != nil {
		slog.Error("export metadata not written", "export", e.job.ID, "err", err)
		r.mu.Lock()
		apply(&e.job)
		r.mu.Unlock()
	}
	r.mu.Lock()
	e.cancel = nil
	id, ch := e.job.ID, e.job.ChannelID
	r.mu.Unlock()
	slog.Info("export ended", "export", id, "channel", ch, "state", state)
}

// persistEntry writes e's current Job to disk.
func (r *Runner) persistEntry(e *entry) error { return r.commit(e, nil) }

// commit writes e's Job with change applied, then applies change to the
// live Job too (only if the write succeeded). The change is merged into the
// current Job rather than replacing it, so an orphan mark made meanwhile
// survives, and the snapshot is taken under persistMu, so a concurrent
// writer's later write carries this change as well. An Export deleted
// before commit got persistMu is not written back.
func (r *Runner) commit(e *entry, change func(*Job)) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	r.mu.Lock()
	j := e.job
	deleted := r.jobs[j.ID] != e
	r.mu.Unlock()
	if deleted {
		return nil
	}
	if change != nil {
		change(&j)
	}
	if err := r.persist(j); err != nil {
		return err
	}
	if change != nil {
		r.mu.Lock()
		change(&e.job)
		r.mu.Unlock()
	}
	return nil
}

func (r *Runner) snapshot(e *entry) Job {
	j := e.job
	if j.State == StateRunning {
		j.Progress = &Progress{DoneBytes: e.done.Load(), TotalBytes: e.total.Load()}
	}
	return j
}

// write plans p, writes e's file and completes the job. Order matters for a
// crash: the file is fsynced, renamed, the directory synced, and only then
// is the completed metadata written, so a completed job always has its
// file. On any error the temp file is removed.
func (r *Runner) write(ctx context.Context, e *entry, p Preflight) error {
	r.mu.Lock()
	j := e.job
	r.mu.Unlock()
	tracks, err := p.Tracks()
	if err != nil {
		return err
	}
	layout, err := mp4mux.Plan(ctx, tracks)
	if err != nil {
		return err
	}
	size := layout.Size()
	e.total.Store(size)
	if free, err := r.Free(); err == nil && free < uint64(size+diskMargin(size)) {
		return &FailError{Failure{Code: CodeDiskInsufficient,
			Detail: fmt.Sprintf("the file needs %d bytes and %d are free", size, free)}}
	}

	dir := r.dir(j.ChannelID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := r.tempPath(j)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	var out io.Writer = f
	if r.WrapWriter != nil {
		out = r.WrapWriter(f)
	}
	fail := func(err error) error {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := layout.WriteTo(ctx, out, func(done, total int64) { e.done.Store(done) }); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	final := r.filePath(j)
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := store.SyncDir(dir); err != nil {
		os.Remove(final)
		return err
	}
	now := time.Now().UTC()
	if err := r.commit(e, func(j *Job) {
		j.State, j.FinishedAt, j.SizeBytes, j.Error = StateCompleted, &now, size, nil
	}); err != nil {
		os.Remove(final)
		return err
	}
	r.mu.Lock()
	e.finished = true
	e.cancel = nil
	r.mu.Unlock()
	e.done.Store(size)
	return nil
}

// Busy reports whether channelID has a queued or running Export.
func (r *Runner) Busy(channelID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.jobs {
		if e.job.ChannelID == channelID && e.job.Active() {
			return true
		}
	}
	return false
}

// Cancel cancels a queued or running Export. A running one ends when its
// write notices, and Cancel does not wait for that.
func (r *Runner) Cancel(id string) error {
	r.mu.Lock()
	e := r.jobs[id]
	if e == nil {
		r.mu.Unlock()
		return ErrNotFound
	}
	if !e.job.Active() {
		r.mu.Unlock()
		return ErrNotActive
	}
	queued := r.cancelLocked(e)
	r.mu.Unlock()
	if queued {
		r.finish(e, StateCanceled, 0, nil)
	}
	return nil
}

// cancelLocked cancels e and reports whether it was only queued (and so is
// now out of the queue and needs its terminal state stored).
func (r *Runner) cancelLocked(e *entry) bool {
	e.canceled = true
	if e.job.State == StateQueued {
		if i := slices.Index(r.queue, e); i >= 0 {
			r.queue = slices.Delete(r.queue, i, i+1)
			return true
		}
		return false // the worker just took it; it will see canceled
	}
	if e.cancel != nil {
		e.cancel()
	}
	return false
}

// CancelChannel cancels every queued or running Export of channelID without
// waiting for the running one.
func (r *Runner) CancelChannel(channelID string) {
	r.mu.Lock()
	var queued []*entry
	for _, e := range r.jobs {
		if e.job.ChannelID == channelID && e.job.Active() && r.cancelLocked(e) {
			queued = append(queued, e)
		}
	}
	r.mu.Unlock()
	for _, e := range queued {
		r.finish(e, StateCanceled, 0, nil)
	}
}

// Get returns one Export.
func (r *Runner) Get(id string) (Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.jobs[id]
	if e == nil {
		return Job{}, false
	}
	return r.snapshot(e), true
}

// Latest returns the most recent Export of a channel in any state, which
// stays until a newer one replaces it or it is deleted.
func (r *Runner) Latest(channelID string) (Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.latest[channelID]
	if e == nil {
		return Job{}, false
	}
	return r.snapshot(e), true
}

// Detach disowns the Exports of channelID, which was deleted: they stay
// listed and downloadable, but no Export is its latest until a channel
// created under that ID starts one. The mark is stored with each Export, so
// it survives a restart. Cancel its active ones first.
func (r *Runner) Detach(channelID string) error {
	r.mu.Lock()
	changed := r.detachLocked(channelID)
	r.mu.Unlock()
	return r.persistAll(changed)
}

// detachLocked marks channelID's Exports and returns the ones that changed.
func (r *Runner) detachLocked(channelID string) []*entry {
	var changed []*entry
	for _, e := range r.jobs {
		if e.job.ChannelID == channelID && !e.job.Orphaned {
			e.job.Orphaned = true
			changed = append(changed, e)
		}
	}
	delete(r.latest, channelID)
	return changed
}

func (r *Runner) persistAll(entries []*entry) error {
	var errs []error
	for _, e := range entries {
		if err := r.persistEntry(e); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// List returns the Exports of channelID (every channel when empty), newest
// first.
func (r *Runner) List(channelID string) []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Job{}
	for _, e := range r.jobs {
		if channelID == "" || e.job.ChannelID == channelID {
			out = append(out, r.snapshot(e))
		}
	}
	slices.SortFunc(out, func(a, b Job) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// Delete removes an ended Export and its file. It holds persistMu
// throughout, so no metadata write of the Export lands after its removal.
func (r *Runner) Delete(id string) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	r.mu.Lock()
	e := r.jobs[id]
	if e == nil {
		r.mu.Unlock()
		return ErrNotFound
	}
	if e.job.Active() {
		r.mu.Unlock()
		return ErrActive
	}
	j := e.job
	delete(r.jobs, id)
	if r.latest[j.ChannelID] == e {
		delete(r.latest, j.ChannelID)
		for _, o := range r.jobs {
			if o.job.ChannelID == j.ChannelID && !o.job.Orphaned && (r.latest[j.ChannelID] == nil || o.job.CreatedAt.After(r.latest[j.ChannelID].job.CreatedAt)) {
				r.latest[j.ChannelID] = o
			}
		}
	}
	r.mu.Unlock()
	var errs []error
	for _, p := range []string{r.filePath(j), r.tempPath(j), r.metaPath(j)} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// File returns the path of a completed Export's file.
func (r *Runner) File(id string) (string, Job, error) {
	j, ok := r.Get(id)
	if !ok {
		return "", Job{}, ErrNotFound
	}
	if j.State != StateCompleted {
		return "", j, ErrNoFile
	}
	return r.filePath(j), j, nil
}

// Close is the gateway shutdown: it refuses new Exports, fails the queued
// ones and the running one with gateway_restarted (as Recover would after a
// crash, but with the metadata written and the temp file removed), and
// returns once the worker has finished. An Export an operator had already
// canceled stays canceled.
func (r *Runner) Close() {
	r.Shutdown()
	r.wg.Wait()
}

// Shutdown starts Close without waiting for the running job, so a caller can
// stop what the job depends on in the meantime. Close joins it.
func (r *Runner) Shutdown() {
	r.mu.Lock()
	r.closed = true
	var queued []*entry
	for _, e := range r.queue {
		if !e.canceled {
			queued = append(queued, e)
		}
	}
	r.queue = nil
	r.mu.Unlock()
	// Cancelling the root context ends the running job; run() sees it as
	// the gateway stopping.
	r.stop()
	for _, e := range queued {
		r.finish(e, StateFailed, 0, &Failure{Code: CodeGatewayRestarted, Detail: "the gateway stopped before this export started"})
	}
}

// Recover cleans up after a crash or a stop. It deletes temp files, turns
// every queued or running Export into a failed one (removing a file it may
// have left) and a completed Export whose file is gone into file_missing. It
// also loads every Export of every channel directory, including those of
// deleted channels, so they can be listed and downloaded by ID. An Export
// of a channel for which exists is false (one deleted by a gateway that
// died before it stored the mark) is detached as Detach would; nil exists
// means every channel exists.
func (r *Runner) Recover(exists func(channelID string) bool) error {
	entries, err := os.ReadDir(r.dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	loaded := map[string]*entry{}
	var errs []error
	for _, d := range entries {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(r.dataDir, d.Name(), DirName)
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if strings.HasSuffix(f.Name(), ".tmp") || strings.HasPrefix(f.Name(), ".tmp-") {
				if err := os.Remove(filepath.Join(dir, f.Name())); err != nil && !os.IsNotExist(err) {
					errs = append(errs, err)
				}
			}
		}
		for _, f := range files {
			id, ok := strings.CutSuffix(f.Name(), ".json")
			if !ok || !ValidID(id) {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				errs = append(errs, err)
				continue
			}
			var j Job
			if err := json.Unmarshal(raw, &j); err != nil || j.ID != id {
				slog.Warn("export metadata unreadable", "file", filepath.Join(dir, f.Name()), "err", err)
				continue
			}
			j.ChannelID = d.Name()
			j.Progress = nil
			changed := false
			switch j.State {
			case StateQueued, StateRunning:
				os.Remove(r.filePath(j))
				now := time.Now().UTC()
				j.State, j.FinishedAt = StateFailed, &now
				j.Error = &Failure{Code: CodeGatewayRestarted, Detail: "the gateway restarted before this export finished"}
				changed = true
			case StateCompleted:
				if _, err := os.Stat(r.filePath(j)); err != nil {
					now := time.Now().UTC()
					j.State, j.FinishedAt = StateFailed, &now
					j.Error = &Failure{Code: CodeFileMissing, Detail: "the export's file is gone"}
					changed = true
				}
			}
			if !j.Orphaned && exists != nil && !exists(j.ChannelID) {
				j.Orphaned = true
				changed = true
			}
			if changed {
				if err := r.persist(j); err != nil {
					errs = append(errs, err)
				}
			}
			loaded[j.ID] = &entry{job: j}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.jobs = loaded
	r.queue = nil
	r.latest = map[string]*entry{}
	for _, e := range loaded {
		if e.job.Orphaned {
			continue
		}
		if l := r.latest[e.job.ChannelID]; l == nil || e.job.CreatedAt.After(l.job.CreatedAt) {
			r.latest[e.job.ChannelID] = e
		}
	}
	return errors.Join(errs...)
}
