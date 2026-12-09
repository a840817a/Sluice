// Package diskusage measures how many bytes each top-level directory of the
// data directory holds, and how much room the filesystem under it has left.
//
// A walk is the measurement. Between walks the figures follow the segments
// the gateway writes and removes, so a channel's number moves as it ingests
// without anyone re-reading its directory. A segment written while its
// directory is being walked may be counted twice, or not at all, until the
// next walk replaces the figures; that error is accepted rather than paid
// for with a lock that a segment write would wait on.
package diskusage

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/metrics"
	"github.com/a840817a/sluice/internal/store"
)

const (
	// walkInterval is how often every directory is walked again, to catch
	// what changed behind the gateway's back.
	walkInterval = time.Hour
	// spaceInterval is how often the metrics learn the filesystem's free
	// and total bytes.
	spaceInterval = 30 * time.Second
)

// SpaceFunc reports the free and total bytes of the filesystem that holds
// path. An error means the space is unknown.
type SpaceFunc func(path string) (free, total uint64, err error)

// Figures is what one directory holds, in file length rather than allocated
// blocks. Export is what is under its exports/ directory; Data is everything
// else, including temp files and staging directories.
type Figures struct {
	Data, Export int64
}

// Measured is what one walk of a directory found, with what the trimmer needs
// to judge it: when the walk began, and how much of Data it found in the
// decrypt conversion's staging directory.
type Measured struct {
	// Figures are as Tracker.Figures reports them: the walk's, moved by the
	// segments written and removed since.
	Figures
	// WalkStart is when the walk that set Data began, taken before it
	// measured anything. A change made before it is in Data.
	WalkStart time.Time
	// Overlapped is whether Data may count bytes deleted behind the meters:
	// a Request came after the walk that set it began. A Lost needs no such
	// mark: the walk subtracts what was lost while it measured (exact for a
	// file it counted, low for one already gone), and a Lost after it is
	// subtracted from its figure. The next walk no Request overlaps clears
	// it.
	Overlapped bool
	// Staging is the part of Data the same walk found under the staging
	// directory (store.StagingDirName) of the directory. It is not media
	// and goes without a Lost report, so a byte limit must not count it.
	// Segments written and removed since do not move it.
	Staging int64
}

// Leftover is a top-level directory of the data directory that is not the
// directory of a configured channel.
type Leftover struct {
	Name string
	Figures
}

// Report is the gateway's disk use as of now.
type Report struct {
	// Free and Total are nil when the space is unknown.
	Free, Total *uint64
	// Used is the sum of every walked directory, channels and leftovers.
	Used      int64
	Leftovers []Leftover
}

// Tracker holds the figures of every top-level directory of a data directory.
// It is safe for concurrent use.
type Tracker struct {
	dataDir string
	// configured lists the channel IDs; isChannel says whether one id is
	// configured. A configured channel with no directory yet holds 0/0.
	configured func() []string
	isChannel  func(id string) bool
	space      SpaceFunc
	// spaceEvery is how often the filesystem gauges are refreshed.
	spaceEvery time.Duration
	// now reads the clock; tests replace it.
	now func() time.Time
	// beforeMeasure, when set, runs as a walk starts measuring; see
	// SetBeforeMeasure.
	beforeMeasure func(name string)
	// onSpace, when set, is handed every reading of the space, failed or not.
	onSpace func(free, total uint64, err error)

	mu      sync.Mutex
	dirs    map[string]*entry
	pending map[string]struct{}
	cancel  context.CancelFunc
	done    chan struct{}
	// wake tells the background goroutine that pending is not empty.
	wake chan struct{}
}

// entry is one directory's figures. They are reported only once a walk has
// set them: before that they hold only what segments added since.
type entry struct {
	figures Figures
	walked  bool
	// walkStart and staging are the last walk's: when it began, and the
	// bytes of Data it found in the staging directory.
	walkStart time.Time
	staging   int64
	// requests counts the Requests for the directory and lost the bytes
	// ever reported Lost; a walk reads both before it measures and again
	// when it stores its figure, under the same lock. overlapped is the
	// last walk's verdict, or set by a Request since.
	requests   uint64
	lost       int64
	overlapped bool
	// channel is whether the last walk found the directory to be a
	// configured channel's. A segment's bytes go by it rather than asking
	// again, so that storing a segment never waits on the channel store.
	channel bool
}

// New returns a Tracker over dataDir. It measures nothing until Start runs it
// or a caller walks.
func New(dataDir string, configured func() []string, isChannel func(string) bool, space SpaceFunc) *Tracker {
	return &Tracker{
		dataDir:    dataDir,
		configured: configured,
		isChannel:  isChannel,
		space:      space,
		spaceEvery: spaceInterval,
		now:        time.Now,
		dirs:       make(map[string]*entry),
		pending:    make(map[string]struct{}),
		wake:       make(chan struct{}, 1),
	}
}

// SetSpace replaces the function that reads the filesystem's space; tests use
// it to say what the space is, or that it is unknown.
func (t *Tracker) SetSpace(space SpaceFunc) {
	t.mu.Lock()
	t.space = space
	t.mu.Unlock()
}

// SetBeforeMeasure sets a function that every walk calls, with the
// directory's name, after it has read what it compares at its end and
// before it measures anything: a change it makes falls inside the walk.
// Tests use it to make a walk overlap a deletion without racing one.
func (t *Tracker) SetBeforeMeasure(fn func(name string)) {
	t.mu.Lock()
	t.beforeMeasure = fn
	t.mu.Unlock()
}

// SetOnSpace sets a function that is handed every reading of the filesystem's
// free and total space, with the error of one that failed (the figures are 0
// then), on the goroutine that took it. It must return quickly and must not
// call the Tracker.
func (t *Tracker) SetOnSpace(onSpace func(free, total uint64, err error)) {
	t.mu.Lock()
	t.onSpace = onSpace
	t.mu.Unlock()
}

func (t *Tracker) spaceFunc() SpaceFunc {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.space
}

// Start runs the background goroutines. One walks: everything now, everything
// again every hour, and each directory Request names. The other keeps the
// filesystem gauges current, so that a walk, which can take minutes over a
// large directory, does not hold them back. Both end with ctx or with Stop.
func (t *Tracker) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	t.mu.Lock()
	t.cancel, t.done = cancel, done
	t.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { t.runWalks(ctx) })
	wg.Go(func() { t.runSpace(ctx) })
	go func() {
		wg.Wait()
		close(done)
	}()
}

// Stop ends the goroutines Start began and waits for them; a walk under way
// is abandoned. It does nothing when none runs.
func (t *Tracker) Stop() {
	t.mu.Lock()
	cancel, done := t.cancel, t.done
	t.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (t *Tracker) runWalks(ctx context.Context) {
	t.walkAll(ctx)
	walks := time.NewTicker(walkInterval)
	defer walks.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-walks.C:
			t.walkAll(ctx)
		case <-t.wake:
			t.walkPending(ctx)
		}
	}
}

func (t *Tracker) runSpace(ctx context.Context) {
	t.refreshSpace()
	space := time.NewTicker(t.spaceEvery)
	defer space.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-space.C:
			t.refreshSpace()
		}
	}
}

// WalkAll measures every top-level directory of the data directory and every
// configured channel, one after the other. A directory that is gone drops out.
func (t *Tracker) WalkAll() { t.walkAll(context.Background()) }

func (t *Tracker) walkAll(ctx context.Context) {
	names := map[string]struct{}{}
	if entries, err := os.ReadDir(t.dataDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				names[e.Name()] = struct{}{}
			}
		}
	}
	for _, id := range t.configured() {
		names[id] = struct{}{}
	}
	t.mu.Lock()
	for name := range t.dirs {
		names[name] = struct{}{}
	}
	t.mu.Unlock()
	t.walkNames(ctx, names)
}

func (t *Tracker) walkPending(ctx context.Context) {
	t.mu.Lock()
	names := t.pending
	t.pending = make(map[string]struct{})
	t.mu.Unlock()
	t.walkNames(ctx, names)
}

func (t *Tracker) walkNames(ctx context.Context, names map[string]struct{}) {
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	slices.Sort(sorted)
	for _, name := range sorted {
		if !t.walk(ctx, name) {
			return
		}
	}
	t.refreshSpace()
}

// Walk measures one top-level directory and replaces its figures with the
// result. A configured channel whose directory does not exist holds 0/0; any
// other directory that does not exist drops out.
func (t *Tracker) Walk(name string) { t.walk(context.Background(), name) }

// walk is Walk, abandoned when ctx ends: half a sum is not a measurement, so
// the figures stay as they were and walk reports false.
func (t *Tracker) walk(ctx context.Context, name string) bool {
	// Read before anything is measured: a Lost or Request after it, up to
	// the store below under the same lock, falls inside this walk.
	t.mu.Lock()
	var requests uint64
	var lost int64
	if e := t.dirs[name]; e != nil {
		requests, lost = e.requests, e.lost
	}
	hook := t.beforeMeasure
	t.mu.Unlock()
	// Taken before anything is measured: a step that ended before this
	// instant is in the figure the walk sets.
	start := t.now()
	if hook != nil {
		hook(name)
	}
	fig, staging, exists, err := measure(ctx, filepath.Join(t.dataDir, name))
	if err != nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	channel := t.isChannel(name)
	if !exists && !channel {
		delete(t.dirs, name)
	} else {
		e := t.entryLocked(name)
		// Each file lost while the walk measured was counted by it (taking
		// its size off is exact) or already gone (it undercounts, which
		// keeps more). Only such undercounts take the sum below 0.
		fig.Data = max(0, fig.Data-(e.lost-lost))
		e.figures, e.walked, e.channel = fig, true, channel
		e.walkStart, e.staging = start, staging
		e.overlapped = e.requests != requests
	}
	t.publishLocked(name)
	return true
}

// Request asks for a walk of one directory on the background goroutine. Asks
// that arrive before it gets there are served by one walk. Until a walk that
// begins after it stores its figure, Measured reports the figure Overlapped:
// a caller asks because the directory changed behind the meters.
func (t *Tracker) Request(name string) {
	t.mu.Lock()
	t.pending[name] = struct{}{}
	e := t.entryLocked(name)
	e.requests++
	e.overlapped = true
	t.mu.Unlock()
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// ChannelDeleted is told that the channel is no longer configured: its gauge
// series go, and its directory is walked again as the leftover it now is (or
// as nothing, if it is gone). The channel must already be out of the store, or
// a walk finishing now could put the series back.
func (t *Tracker) ChannelDeleted(id string) {
	t.mu.Lock()
	if e := t.dirs[id]; e != nil {
		e.channel = false
	}
	unpublish(id)
	t.mu.Unlock()
	t.Request(id)
}

// Meter returns the Meter of one directory.
func (t *Tracker) Meter(name string) Meter { return Meter{t: t, name: name} }

// Meter reports the media a channel's directory gains and loses between walks.
type Meter struct {
	t    *Tracker
	name string
}

// Gained adds the n bytes of a segment written.
func (m Meter) Gained(n int64) { m.t.adjust(m.name, n) }

// Lost subtracts the n bytes of a segment removed.
func (m Meter) Lost(n int64) { m.t.adjust(m.name, -n) }

func (t *Tracker) adjust(name string, delta int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.entryLocked(name)
	e.figures.Data = max(0, e.figures.Data+delta)
	if delta < 0 {
		e.lost -= delta
	}
	t.publishLocked(name)
}

// Figures returns what a walk last measured for name, and false until the
// first walk of it has finished.
func (t *Tracker) Figures(name string) (Figures, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.dirs[name]
	if e == nil || !e.walked {
		return Figures{}, false
	}
	return e.figures, true
}

// Measured is Figures with what the last walk of name says of itself, and
// false until the first walk of it has finished.
func (t *Tracker) Measured(name string) (Measured, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.dirs[name]
	if e == nil || !e.walked {
		return Measured{}, false
	}
	return Measured{Figures: e.figures, WalkStart: e.walkStart, Staging: e.staging, Overlapped: e.overlapped}, true
}

// Report returns the gateway's disk use. The filesystem's space is read now.
func (t *Tracker) Report() Report {
	r := Report{Leftovers: []Leftover{}}
	if free, total, err := t.spaceFunc()(t.dataDir); err == nil {
		r.Free, r.Total = &free, &total
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for name, e := range t.dirs {
		if !e.walked {
			continue
		}
		r.Used += e.figures.Data + e.figures.Export
		if !t.isChannel(name) {
			r.Leftovers = append(r.Leftovers, Leftover{Name: name, Figures: e.figures})
		}
	}
	slices.SortFunc(r.Leftovers, func(a, b Leftover) int { return strings.Compare(a.Name, b.Name) })
	return r
}

func (t *Tracker) entryLocked(name string) *entry {
	e := t.dirs[name]
	if e == nil {
		e = &entry{}
		t.dirs[name] = e
	}
	return e
}

// publishLocked sets the gauges of a configured channel whose directory has
// been walked, and deletes the series of anything else.
func (t *Tracker) publishLocked(name string) {
	e := t.dirs[name]
	if e == nil || !e.walked || !e.channel {
		unpublish(name)
		return
	}
	metrics.ChannelDiskBytes.WithLabelValues(name, "data").Set(float64(e.figures.Data))
	metrics.ChannelDiskBytes.WithLabelValues(name, "exports").Set(float64(e.figures.Export))
}

func unpublish(name string) {
	metrics.ChannelDiskBytes.DeleteLabelValues(name, "data")
	metrics.ChannelDiskBytes.DeleteLabelValues(name, "exports")
}

// RefreshSpace reads the filesystem's space now, sets the gauges and hands
// the reading to the function SetOnSpace set.
func (t *Tracker) RefreshSpace() { t.refreshSpace() }

// refreshSpace sets the filesystem gauges. It leaves them alone when the
// space is unknown.
func (t *Tracker) refreshSpace() {
	free, total, err := t.spaceFunc()(t.dataDir)
	if err == nil {
		metrics.DataDirFreeBytes.Set(float64(free))
		metrics.DataDirTotalBytes.Set(float64(total))
	}
	t.mu.Lock()
	onSpace := t.onSpace
	t.mu.Unlock()
	if onSpace != nil {
		onSpace(free, total, err)
	}
}

// measure sums the regular files under dir, and reports how many of the bytes
// in Data lie under its decrypt staging directory. A symlink is not followed,
// and a file or directory that vanishes mid-walk is skipped. exists is false
// when dir is not a directory. The only error is ctx's, when it ends before
// the sum is complete.
func measure(ctx context.Context, dir string) (f Figures, staging int64, exists bool, err error) {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return Figures{}, 0, false, nil
	}
	exports := export.DirName + string(filepath.Separator)
	stagingDir := store.StagingDirName + string(filepath.Separator)
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return nil
		}
		if strings.HasPrefix(rel, exports) {
			f.Export += info.Size()
		} else {
			f.Data += info.Size()
			if strings.HasPrefix(rel, stagingDir) {
				staging += info.Size()
			}
		}
		return nil
	})
	if err != nil {
		return Figures{}, 0, false, err
	}
	return f, staging, true, nil
}
