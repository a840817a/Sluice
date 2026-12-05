package export

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"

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
