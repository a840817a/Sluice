package export

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a840817a/sluice/internal/store"
)

// DirName is the directory inside a channel's directory that holds its
// Exports.
const DirName = "exports"

type entry struct {
	job   Job // guarded by catalogue.mu
	done  atomic.Int64
	total atomic.Int64

	// The Runner's queue state, guarded by catalogue.mu.
	cancel   context.CancelFunc
	canceled bool
	finished bool // write stored the completed state
}

// catalogue is a data directory's Exports: where each one's files are, the
// durable copy of its metadata, which Export is each channel's latest, and
// which Exports are orphaned.
//
// A channel's latest is the Export added last; once that one is orphaned or
// removed, the newest one not orphaned (relatestLocked). An Export is
// orphaned only through orphan.
//
// Lock order: persistMu, then mu. persistMu serializes metadata writes and
// removals; mu guards jobs, latest and every entry (its Job and the Runner's
// queue state, so a job's state and its place in the queue change together)
// and is never held across a file write.
type catalogue struct {
	dataDir string

	// persistMu is the write lock. Every write of a listed job takes its
	// snapshot of the Job inside it, so the last write to disk reflects
	// every state change and orphan mark made before it, and skips a job no
	// longer listed, so no write lands after its removal.
	persistMu sync.Mutex

	mu     sync.Mutex
	jobs   map[string]*entry
	latest map[string]*entry
}

func newCatalogue(dataDir string) *catalogue {
	return &catalogue{dataDir: dataDir, jobs: map[string]*entry{}, latest: map[string]*entry{}}
}

func (c *catalogue) dir(channelID string) string {
	return filepath.Join(store.ChannelDir(c.dataDir, channelID), DirName)
}

func (c *catalogue) metaPath(j Job) string { return filepath.Join(c.dir(j.ChannelID), j.ID+".json") }
func (c *catalogue) filePath(j Job) string { return filepath.Join(c.dir(j.ChannelID), j.ID+".mp4") }
func (c *catalogue) tempPath(j Job) string { return c.filePath(j) + ".tmp" }

// persist writes j's metadata durably, unfenced: for a job not listed yet.
func (c *catalogue) persist(j Job) error {
	j.Progress = nil
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return store.WriteDurable(c.metaPath(j), data, 0o600)
}

// addLocked lists e as the newest job of its channel, and so its latest.
// The caller holds mu.
func (c *catalogue) addLocked(e *entry) {
	c.jobs[e.job.ID] = e
	c.latest[e.job.ChannelID] = e
}

// commit writes e's Job with change applied, then applies change to the
// live Job too (only if the write succeeded). The change is merged into the
// current Job rather than replacing it, so an orphan mark made meanwhile
// survives, and the snapshot is taken under persistMu, so a concurrent
// writer's later write carries this change as well. An Export removed
// before commit got persistMu is not written back.
func (c *catalogue) commit(e *entry, change func(*Job)) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	c.mu.Lock()
	j := e.job
	deleted := c.jobs[j.ID] != e
	c.mu.Unlock()
	if deleted {
		return nil
	}
	if change != nil {
		change(&j)
	}
	if err := c.persist(j); err != nil {
		return err
	}
	if change != nil {
		c.mu.Lock()
		change(&e.job)
		c.mu.Unlock()
	}
	return nil
}

// persistAll writes the current Job of each entry, as commit does.
func (c *catalogue) persistAll(entries []*entry) error {
	var errs []error
	for _, e := range entries {
		if err := c.commit(e, nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *catalogue) snapshot(e *entry) Job {
	j := e.job
	if j.State == StateRunning {
		j.Progress = &Progress{DoneBytes: e.done.Load(), TotalBytes: e.total.Load()}
	}
	return j
}

// orphan marks j orphaned and reports whether it was not already.
func orphan(j *Job) bool {
	if j.Orphaned {
		return false
	}
	j.Orphaned = true
	return true
}

// orphanChannel marks channelID's Exports orphaned in memory, so none is
// its latest, and returns the ones that changed, to be written.
func (c *catalogue) orphanChannel(channelID string) []*entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var changed []*entry
	for _, e := range c.jobs {
		if e.job.ChannelID == channelID && orphan(&e.job) {
			changed = append(changed, e)
		}
	}
	delete(c.latest, channelID)
	return changed
}

// detach orphans channelID's Exports and stores the marks.
func (c *catalogue) detach(channelID string) error {
	return c.persistAll(c.orphanChannel(channelID))
}

// relatestLocked makes channelID's latest its newest Export not orphaned,
// or none. The caller holds mu.
func (c *catalogue) relatestLocked(channelID string) {
	var l *entry
	for _, e := range c.jobs {
		if e.job.ChannelID == channelID && !e.job.Orphaned && (l == nil || e.job.CreatedAt.After(l.job.CreatedAt)) {
			l = e
		}
	}
	if l == nil {
		delete(c.latest, channelID)
		return
	}
	c.latest[channelID] = l
}

// list returns the Exports of channelID (every channel when empty), newest
// first.
func (c *catalogue) list(channelID string) []Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []Job{}
	for _, e := range c.jobs {
		if channelID == "" || e.job.ChannelID == channelID {
			out = append(out, c.snapshot(e))
		}
	}
	slices.SortFunc(out, func(a, b Job) int {
		if n := b.CreatedAt.Compare(a.CreatedAt); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func (c *catalogue) get(id string) (Job, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.jobs[id]
	if e == nil {
		return Job{}, false
	}
	return c.snapshot(e), true
}

func (c *catalogue) latestOf(channelID string) (Job, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.latest[channelID]
	if e == nil {
		return Job{}, false
	}
	return c.snapshot(e), true
}

// remove unlists an ended Export and removes its files. It holds persistMu
// throughout, so no metadata write of the Export lands after its removal.
func (c *catalogue) remove(id string) error {
	c.persistMu.Lock()
	defer c.persistMu.Unlock()
	c.mu.Lock()
	e := c.jobs[id]
	if e == nil {
		c.mu.Unlock()
		return ErrNotFound
	}
	if e.job.Active() {
		c.mu.Unlock()
		return ErrActive
	}
	j := e.job
	delete(c.jobs, id)
	if c.latest[j.ChannelID] == e {
		c.relatestLocked(j.ChannelID)
	}
	c.mu.Unlock()
	var errs []error
	for _, p := range []string{c.filePath(j), c.tempPath(j), c.metaPath(j)} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// fileGone makes a completed Export whose file is gone a failed one.
func fileGone(j *Job, now time.Time) {
	j.State, j.FinishedAt = StateFailed, &now
	j.Error = &Failure{Code: CodeFileMissing, Detail: "the export's file is gone"}
}

// file returns the path of a completed Export's file. An Export whose file
// is gone is stored as failed (fileGone), so the next listing says why
// there is nothing to download; any other trouble with the file is left for
// the caller to meet when it opens it.
func (c *catalogue) file(id string) (string, Job, error) {
	c.mu.Lock()
	e := c.jobs[id]
	var j Job
	if e != nil {
		j = c.snapshot(e)
	}
	c.mu.Unlock()
	if e == nil {
		return "", Job{}, ErrNotFound
	}
	if j.State != StateCompleted {
		return "", j, ErrNoFile
	}
	path := c.filePath(j)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		now := time.Now().UTC()
		err := c.commit(e, func(j *Job) {
			if j.State == StateCompleted {
				fileGone(j, now)
			}
		})
		if err != nil {
			slog.Warn("export metadata not written", "export", id, "err", err)
		}
		return "", Job{}, ErrFileMissing
	}
	return path, j, nil
}

// recover sweeps what a crash or a stop left (see Runner.Recover) and lists
// the Exports on disk in place of those listed.
func (c *catalogue) recover(exists func(channelID string) bool) error {
	entries, err := os.ReadDir(c.dataDir)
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
		dir := filepath.Join(c.dataDir, d.Name(), DirName)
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
				os.Remove(c.filePath(j))
				now := time.Now().UTC()
				j.State, j.FinishedAt = StateFailed, &now
				j.Error = &Failure{Code: CodeGatewayRestarted, Detail: "the gateway restarted before this export finished"}
				changed = true
			case StateCompleted:
				if _, err := os.Stat(c.filePath(j)); err != nil {
					fileGone(&j, time.Now().UTC())
					changed = true
				}
			}
			if !j.Orphaned && exists != nil && !exists(j.ChannelID) {
				orphan(&j)
				changed = true
			}
			if changed {
				if err := c.persist(j); err != nil {
					errs = append(errs, err)
				}
			}
			loaded[j.ID] = &entry{job: j}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jobs = loaded
	c.latest = map[string]*entry{}
	channels := map[string]bool{}
	for _, e := range loaded {
		channels[e.job.ChannelID] = true
	}
	for ch := range channels {
		c.relatestLocked(ch)
	}
	return errors.Join(errs...)
}
