package channel

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/dashingest"
	"github.com/a840817a/sluice/internal/diskusage"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/hlsingest"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/presentation"
	"github.com/a840817a/sluice/internal/progress"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// channelRuntime holds the live state for one running channel.
type channelRuntime struct {
	ID        string
	liveIndex *index.ChannelIndex
	// watcher is the DASH ingest watcher; nil for HLS channels.
	watcher *dashingest.Watcher
	// hls is the HLS ingest watcher; nil for DASH channels.
	hls *hlsingest.Watcher
	// decrypt is the registry of a DASH channel in key mode decrypt, nil for
	// every other channel. ParsedMPD serves the MPD through it (served).
	decrypt *dashdecrypt.Registry
	// processor stores the channel's media while it ingests; nil for a
	// channel started in VOD, which ingests nothing.
	processor *pipeline.Processor
	// media is how anything else gets exclusive use of the stored media; see
	// mediaGate.
	media *mediaGate
	// keys caches AES-128 content keys for HLS channels; nil for DASH channels.
	// Other packages reach what these three know through Source, Serving's
	// Tracks and ResolveKey, never directly.
	keys *hlskey.Cache
	// Source is whichever of the two is actually driving ingestion.
	Source Source
	// Progress counts what this channel has ingested since it was last started.
	// Written by the ingest goroutines, read by the admin API.
	Progress *progress.Counters
	// Broker is the channel's download queue. Held here so status can report its
	// depth and its cumulative drop count — the difference between "still
	// downloading" and "stalled because work was thrown away".
	Broker *queue.Broker
	// headers is the provider shared by Keys, Source and the fetch pool. Holding
	// it here is what lets UpdateConfig rotate origin credentials in place.
	headers *fetch.AtomicHeaders
	// cancel ends the whole runtime. Source and pipeline have child contexts,
	// reached through ingest, so the VOD transition can stop admitting work
	// while allowing work already admitted to finish.
	cancel       context.CancelFunc
	lifecycleCtx context.Context
	ingest       ingestControl
	// wg counts every goroutine started on this channel's behalf, so Stop can
	// join them instead of merely cancelling. Each Add happens either before
	// Start returns or inside a goroutine that is itself already counted, so it
	// can never race the Wait in Stop.
	wg sync.WaitGroup

	// cfg is the channel's configuration. It is behind an atomic because the
	// admin API swaps it while HTTP handlers read it — see Config below.
	// configMu coordinates the store commit and runtime publication with the
	// VOD transition. It is deliberately never held while stopping a runtime:
	// Stop waits for the goroutines that can need this mutex.
	configMu sync.Mutex
	cfg      atomic.Pointer[Config]
	// history is how much of its past the channel keeps, resolved once at
	// launch from the channel's own setting and the gateway's default. The
	// channel's raw History is never read downstream: it is empty for a
	// channel that inherits.
	history gocfg.HistoryConfig
	// trimmer deletes the oldest segments of a Live runtime whose history is
	// limited; nil for every other runtime.
	trimmer *historyTrimmer
	// modes owns the Channel mode and the auto-VOD suppression; every change
	// to either goes through it.
	modes channelModeMachine
	// vod is the channel's VOD: the index and MPD it serves once ingest is
	// complete, and its VOD warnings.
	vod *channelVOD
	// restored is set for a runtime started from a completed transition,
	// which runs no ingest. Its origin MPD comes from the file the transition
	// saved, read at start and again by a retried transition.
	restored bool

	// Written by the watcher goroutine while HTTP handlers read it
	// concurrently, so it is an atomic rather than a plain field.
	staticIngestStart atomic.Pointer[time.Time] // set when a static origin is first detected
	// finishedRunReturned is set once a run of the source has returned with
	// the origin finished. From then on what the source says about the origin
	// can be what that run read rather than what the origin is now, so only
	// superviseSource promotes the channel, when a run returns.
	finishedRunReturned atomic.Bool
}

// newRuntime builds the runtime for a channel from its ingest pipeline. It
// publishes nothing and starts no goroutine: start does both, under m.mu.
// A channel started in VOD ingests nothing, so it gets no processor.
func newRuntime(id string, cfg Config, pl *ingestPipeline) *channelRuntime {
	rt := &channelRuntime{
		ID:        id,
		liveIndex: pl.index,
		watcher:   pl.watcher,
		hls:       pl.hls,
		keys:      pl.keys,
		decrypt:   pl.decrypt,
		Source:    pl.source,
		Progress:  pl.progress,
		Broker:    pl.broker,
		headers:   pl.headers,
		vod:       newChannelVOD(),
		history:   pl.history,
	}
	if !cfg.IsVOD {
		rt.processor = pl.processor
	}
	rt.media = newMediaGate(rt.processor)
	rt.setConfig(cfg)
	return rt
}

// Config returns the channel's current configuration.
//
// It returns a copy by value: callers that read several fields should take one
// snapshot rather than calling this repeatedly, so a concurrent hot update
// cannot leave them mixing fields from two different configurations.
func (rt *channelRuntime) Config() Config {
	if c := rt.cfg.Load(); c != nil {
		return cloneConfig(*c)
	}
	return Config{}
}

// setConfig replaces the channel's configuration. It stores a copy so the
// caller cannot mutate what readers see afterwards.
func (rt *channelRuntime) setConfig(cfg Config) {
	stored := cloneConfig(cfg)
	rt.cfg.Store(&stored)
}

// Mode returns the current channel mode.
func (rt *channelRuntime) Mode() ChannelMode { return rt.modes.Mode() }

// VODIndex returns the full-history index built during the VOD transition, or
// nil if the channel has not completed one.
func (rt *channelRuntime) VODIndex() *index.ChannelIndex { return rt.vod.servedIndex() }

// ActiveIndex returns the index that currently describes what the channel can
// serve: the full-history VOD index once a transition has completed, and the
// live index otherwise.
//
// It is a method rather than a rule each caller reapplies because getting it
// wrong is invisible — reading rt.liveIndex directly on a transitioned channel
// silently serves the live window instead of the full asset. Note that
// ModeStaticIngesting deliberately stays on the live index: segments are still
// arriving, and the VOD index does not exist yet.
func (rt *channelRuntime) ActiveIndex() *index.ChannelIndex {
	if rt.Mode() == ModeVOD {
		if vod := rt.VODIndex(); vod != nil {
			return vod
		}
	}
	return rt.liveIndex
}

// FinalDuration returns the mediaPresentationDuration announced by the origin
// final MPD, or 0 when the origin did not announce one.
func (rt *channelRuntime) FinalDuration() time.Duration {
	return rt.vod.duration()
}

// StaticIngestStartTime returns when a static origin was first detected, or
// the zero time if that has not happened.
func (rt *channelRuntime) StaticIngestStartTime() time.Time {
	if t := rt.staticIngestStart.Load(); t != nil {
		return *t
	}
	return time.Time{}
}

func (rt *channelRuntime) setStaticIngestStart(t time.Time) { rt.staticIngestStart.Store(&t) }

// autoVODAllowed reports whether a clean source completion may transition this
// channel to VOD, lifting the suppression a restore installed once the origin
// has produced a segment this run. Progress.AddStored only counts segments the
// index accepted as new, so its total growing is exactly "something new".
func (rt *channelRuntime) autoVODAllowed() bool {
	return rt.modes.AutoAllowed(rt.Progress.Snapshot().SegmentsStored)
}

// IsHLSSource reports whether this channel ingests HLS.
//
// It reads the runtime that was actually built rather than the configuration
// that asked for it.
func (rt *channelRuntime) IsHLSSource() bool { return rt.hls != nil }

// ParsedMPD returns the most recently fetched origin MPD, or nil for HLS
// channels, which have no MPD at all. Once the channel is VOD it is that MPD
// with every period the VOD index holds put back (Description.VOD).
//
// On a DASH decrypt channel the AdaptationSets it decrypted carry no
// ContentProtection, and the representations it refused are left out
// (served). Every manifest, playlist and track list is built from what
// this returns, so none of them signals protection for content stored clear
// or lists a representation that has nothing stored.
func (rt *channelRuntime) ParsedMPD() *imdp.ParsedMPD {
	if p := rt.vod.mpd(); p != nil {
		return rt.served(p)
	}
	if d := rt.description(); d != nil {
		return rt.served(d.Live())
	}
	return nil
}

// description returns a DASH channel's DASH description: the one a runtime
// restored in VOD read back from disk, otherwise the one its watcher keeps.
// It is nil for an HLS channel.
func (rt *channelRuntime) description() *dashingest.Description {
	if d := rt.vod.restoredDescription(); d != nil {
		return d
	}
	if rt.watcher == nil {
		return nil
	}
	return rt.watcher.Description()
}

// served is p as the channel serves it: p itself, unless the channel
// decrypts, when its registry says what of p it serves.
func (rt *channelRuntime) served(p *imdp.ParsedMPD) *imdp.ParsedMPD {
	if p == nil || rt.decrypt == nil {
		return p
	}
	return rt.decrypt.Serve(p)
}

// Manager starts and stops channels at runtime.
type Manager struct {
	mu sync.RWMutex
	// operationGate admits ordinary single-channel lifecycle operations. StopAll
	// takes it exclusively so shutdown neither misses a start in progress nor
	// permits a new one while it is draining the runtimes it detached.
	operationGate sync.RWMutex
	// operationLocks serializes lifecycle operations for one channel without
	// making an unrelated channel wait for a slow Stop callback. Entries are
	// removed after their last holder or waiter leaves.
	operationLocksMu sync.Mutex
	operationLocks   map[string]*channelOperationLock
	gwCfg            gocfg.Config // gateway-level config (data dir, worker counts, etc.)
	presentations    *presentation.Generator
	// vod owns the files a VOD transition writes and a VOD restore reads.
	vod      vodAsset
	runtimes map[string]*channelRuntime
	// store is where every channel's configuration lives. The manager is the
	// only writer, and a channel runs only while it is in the store.
	store      *Store
	onVODReady func(channelID string) // optional; called after any successful VOD transition
	// suppressVOD carries the "do not auto-transition" mark across the restart
	// that RestoreToLive performs. It cannot live on the channelRuntime because that
	// restart builds a new one; start consumes the entry and clears it.
	suppressVOD map[string]bool
	// exports queues and runs the Exports of every channel, one at a time.
	exports *export.Runner
	// usage measures what each directory of the data dir holds. Boot starts
	// its goroutine and StopAll ends it.
	usage *diskusage.Tracker
	// lowSpace holds ingest while the data dir's filesystem is short of
	// room; usage hands it every reading of the space.
	lowSpace *lowSpaceHold
}

// NewManager creates a Manager over the channel configurations in chStore. gwCfg
// supplies gateway-level defaults.
func NewManager(gwCfg gocfg.Config, chStore *Store) *Manager {
	presentations := presentation.NewGenerator(gwCfg)
	m := &Manager{
		gwCfg:          gwCfg,
		presentations:  presentations,
		vod:            vodAsset{dataDir: gwCfg.Store.DataDir, render: presentations},
		store:          chStore,
		runtimes:       make(map[string]*channelRuntime),
		suppressVOD:    make(map[string]bool),
		operationLocks: make(map[string]*channelOperationLock),
	}
	m.exports = export.NewRunner(gwCfg.Store.DataDir, m.holdForExport)
	m.usage = diskusage.New(gwCfg.Store.DataDir, m.channelIDs, m.hasChannel, store.Space)
	m.lowSpace = newLowSpaceHold(gwCfg.Store.LowSpace.WarnBytes, gwCfg.Store.LowSpace.StopBytes)
	m.usage.SetOnSpace(m.lowSpace.Observe)
	// An Export's file appears when it completes and goes when it is deleted.
	m.exports.Changed = m.usage.Request
	return m
}

// SetOnVODReady installs an optional completion observer. Required artifacts
// and VOD configuration are persisted by the manager regardless of this hook.
// The observer receives the channel's ID, runs after optional artifacts and
// is joined by Stop.
func (m *Manager) SetOnVODReady(fn func(channelID string)) {
	m.mu.Lock()
	m.onVODReady = fn
	m.mu.Unlock()
}

// startEnabled starts every enabled channel in the store. A channel that fails to start, or
// whose stored ID is not a valid channel ID — the store file can be edited by
// hand — is logged and skipped, so one bad channel does not keep the others
// down.
// Boot brings the Manager up: it settles the Exports a crash or a stop
// left behind, then starts every enabled channel. Recovery comes first,
// before any channel starts: it clears the temp files and settles the state
// of the Exports a crash or a stop interrupted. A failure there is not worth
// refusing to start for; it is logged and the Exports it concerns stay as
// they were.
func (m *Manager) Boot(ctx context.Context) {
	if err := m.recoverExports(); err != nil {
		slog.Warn("recovering interrupted exports", "err", err)
	}
	m.usage.Start(ctx)
	// One reading before any channel starts, so that a gateway booted below
	// the stop level holds its channels before they write a segment.
	m.usage.RefreshSpace()
	m.startEnabled(ctx)
}

func (m *Manager) startEnabled(ctx context.Context) {
	for id, cfg := range m.store.List() {
		if !cfg.Enabled {
			continue
		}
		if !ValidChannelID(id) {
			slog.Error("channel not started: invalid id in the channel store", "id", id)
			continue
		}
		op, err := m.admit(id, opStart)
		if err != nil {
			slog.Error("channel start refused", "id", id, "err", err)
			continue
		}
		_, err = m.start(ctx, id, cfg)
		op.end()
		if err != nil {
			slog.Error("channel start failed", "id", id, "err", err)
		}
	}
}

// start launches all goroutines for a channel. Idempotent: if already running,
// the existing runtime is returned unchanged. id's operation lock must be held,
// and cfg must be the channel's stored configuration: every entry point that
// calls it (Create, startEnabled, the restarts) persists first.
//
// The order here carries meaning that is easy to break: the ingest machinery is
// built before the runtime that publishes it, the runtime is registered before
// ingest starts, and a VOD channel returns before any ingest goroutine is
// launched at all. What each piece is made of lives in newIngestPipeline.
func (m *Manager) start(parentCtx context.Context, id string, cfg Config) (*channelRuntime, error) {
	m.mu.RLock()
	if rt, ok := m.runtimes[id]; ok {
		m.mu.RUnlock()
		return rt, nil // already running
	}
	m.mu.RUnlock()

	// A conversion a crash interrupted is finished or undone before the
	// index is rebuilt, so it sees whole AdaptationSet directories. One that
	// cannot be keeps the channel down: ingest would write into a directory
	// whose other copy recovery has not dared to remove.
	var decrypt *dashdecrypt.Registry
	if cfg.IsDASHDecrypt() {
		var err error
		if decrypt, err = openDecryptRegistry(m.gwCfg, id, cfg); err != nil {
			return nil, fmt.Errorf("recover interrupted decryption: %w", err)
		}
	}

	// Consume the mark left by RestoreToLive. Without it the restore is futile:
	// the origin is normally still finished, so the source would complete
	// cleanly again within seconds and put the channel straight back into VOD.
	m.mu.Lock()
	suppress := m.suppressVOD[id]
	delete(m.suppressVOD, id)
	m.mu.Unlock()

	lifecycleCtx, cancel := context.WithCancel(parentCtx)
	sourceCtx, sourceCancel := context.WithCancel(lifecycleCtx)
	poolCtx, poolCancel := context.WithCancel(lifecycleCtx)

	pl := newIngestPipeline(m.gwCfg, id, cfg, decrypt)
	pl.processor.SetUsage(m.usage.Meter(id))
	var parsedMPD func() *imdp.ParsedMPD
	if pl.watcher != nil {
		parsedMPD = pl.watcher.Description().Live
	} else {
		parsedMPD = func() *imdp.ParsedMPD { return nil }
	}
	ingest := newChannelIngest(sourceCancel, poolCancel, pl.broker, parsedMPD)

	rt := newRuntime(id, cfg, pl)
	logHistory(id, cfg, rt.history)
	// Asked by the pool, not told to it: a channel started during a hold is
	// held from its first task.
	pl.pool.SetHold(func() bool { return m.ingestHeld(rt) })
	rt.cancel = cancel
	rt.lifecycleCtx = lifecycleCtx
	rt.ingest = ingest
	initial := ModeLive
	if cfg.IsVOD {
		rt.restored = true
		ingest.rest()
		initial = m.restoreVOD(rt)
	}
	// The baseline is the same number newIngestPipeline seeded into progress,
	// so "stored has grown past it" means a segment arrived during this run and
	// not before it.
	rt.modes.begin(initial, suppress, storedSegments(pl.index))
	if !cfg.IsVOD {
		rt.trimmer = m.newHistoryTrimmer(rt)
	}

	m.mu.Lock()
	m.runtimes[id] = rt
	m.launchDecrypt(lifecycleCtx, rt)

	// VOD channels are fully served from disk; no ingest goroutines needed.
	if cfg.IsVOD {
		m.mu.Unlock()
		slog.Info("channel started", "id", id)
		return rt, nil
	}

	// Count and launch while the runtime is published under m.mu. Stop removes
	// it under the same lock before calling Wait, so it cannot observe a zero
	// WaitGroup between publication and this Add.
	m.launchIngest(sourceCtx, poolCtx, lifecycleCtx, rt, cfg, pl, ingest)
	m.mu.Unlock()

	slog.Info("channel started", "id", id)
	return rt, nil
}

// TransitionToVOD triggers a manual live→VOD transition for a channel.
// A failed rebuild can be retried without restarting ingest. Returns an error
// if the channel is not running or already in VOD/transitioning mode.
func (m *Manager) TransitionToVOD(id string) error {
	// The whole check-and-launch runs under the read lock, because this is the
	// one place a goroutine is added to a channel from outside that channel's
	// own goroutines. Stop deletes the runtime under the write lock before it
	// waits, so holding the read lock here means either we still see the runtime
	// and Stop has not begun waiting, or it is already gone and we refuse —
	// never an Add racing a Wait.
	m.mu.RLock()
	defer m.mu.RUnlock()

	rt, ok := m.runtimes[id]
	if !ok {
		if _, stored := m.store.Get(id); stored {
			return fmt.Errorf("%w: %q", ErrChannelNotRunning, id)
		}
		return ErrChannelNotFound
	}
	// Claim before launching the goroutine. Besides making the operation's
	// acceptance truthful, this is what makes a simultaneous clean source
	// completion and a manual request have exactly one winner. A manual claim
	// also retries a failed transition and overrides a restore's suppression.
	if from, ok := rt.modes.Claim(claimManual); !ok {
		return fmt.Errorf("%w: channel %q is %s", ErrWrongMode, id, from)
	}
	slog.Info("channel transitioning to VOD", "id", rt.ID, "trigger", "manual")
	rt.wg.Add(1)
	go func() { defer rt.wg.Done(); newVODTransition(m, rt).Run(rt.lifecycleCtx) }()
	return nil
}

// awaitStaticIngestComplete keeps a completed source visibly static-ingesting
// while the already admitted work drains. The claim is the automatic side of
// the manual/automatic race: a manual request can claim the
// transition during this wait and thereby becomes the only one to run it.
func (m *Manager) awaitStaticIngestComplete(rt *channelRuntime) {
	ctx := rt.lifecycleCtx
	if !rt.ingest.AwaitDrain(ctx) {
		return
	}
	if _, ok := rt.modes.Claim(claimAuto); !ok {
		return
	}
	slog.Info("channel transitioning to VOD", "id", rt.ID, "trigger", "auto")
	newVODTransition(m, rt).Run(ctx)
}

// Stop shuts down the channel's goroutines and does not return until they have
// all exited.
//
// Joining rather than merely cancelling is what makes an admin restart safe: the
// replacement channel writes to the same segment files and the same
// segments.jsonl, so a predecessor still inside the processor would interleave
// with it — and a sidecar compaction on either side would drop the other's
// records.
//
// The lock is released before the wait, deliberately. Every HTTP handler reaches
// its channel through Get, which takes m.mu for reading; waiting under the write
// lock would stall the entire gateway for as long as one channel takes to drain.
// The runtime is removed from the map first, so nothing new can find it while it
// is winding down.
//
// Nothing in production calls Stop. The operator's stop is StopChannel, which
// also stores that the channel is not to run; Stop leaves the stored
// configuration alone, and tests use it to stop a single channel and leave
// its config in place, including those that race a stop against other
// operations. The restarts and Delete call stop directly. deadcode lists
// Stop; that is expected.
func (m *Manager) Stop(id string) error {
	op, err := m.admit(id, opStop)
	if err != nil {
		return err
	}
	defer op.end()
	return m.stop(id)
}

// StopChannel is the operator's stop: the channel's runtime ends as Stop ends
// it, with everything on disk kept, and the store says the channel is not to
// run (Enabled false), so it stays down across a gateway restart until
// Restart starts it. Both happen or neither.
//
// The refusals are checked, and the new intent written, while the runtime is
// still registered, under the manager's write lock. A refused or failed stop
// therefore leaves the channel serving, and nothing can claim a manual VOD
// transition (TransitionToVOD holds the read lock) between the mode check
// and the removal. The write is the only I/O under that lock; the wait for
// the runtime's goroutines, which can be long, is outside it as in Stop.
// An Export is refused by admission, under the operation lock every Export's
// start also takes.
func (m *Manager) StopChannel(id string) error {
	op, err := m.admit(id, opStopChannel)
	if err != nil {
		return err
	}
	defer op.end()
	if _, ok := m.store.Get(id); !ok {
		return ErrChannelNotFound
	}

	m.mu.Lock()
	rt, ok := m.runtimes[id]
	if !ok {
		m.mu.Unlock()
		return ErrChannelNotRunning
	}
	if mode := rt.Mode(); mode == ModeTransitioning {
		m.mu.Unlock()
		return fmt.Errorf("%w: channel %q is %s", ErrWrongMode, id, mode)
	}
	if _, err := m.store.Update(id, func(c *Config) { c.Enabled = false }); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("store error: %w", err)
	}
	delete(m.runtimes, id)
	m.mu.Unlock()

	m.wind(id, rt)
	return nil
}

// stop is Stop with id's operation lock already held.
func (m *Manager) stop(id string) error {
	m.mu.Lock()
	rt, ok := m.runtimes[id]
	if !ok {
		m.mu.Unlock()
		return ErrChannelNotRunning
	}
	delete(m.runtimes, id)
	m.mu.Unlock()

	m.wind(id, rt)
	return nil
}

// wind ends a runtime that has left the map: it cancels it, joins every
// goroutine it counted and closes its stores. Neither the manager lock nor
// the channel's config lock is held, since the wait can be long.
func (m *Manager) wind(id string, rt *channelRuntime) {
	rt.cancel()
	rt.wg.Wait()
	rt.closeStores()
	slog.Info("channel stopped", "id", id)
}

// closeStores stops the runtime's key cache writing to disk. It runs after
// the runtime's goroutines are joined, since a VOD transition they ran may
// still have needed a durable key checkpoint; a player's key request is not
// one of them and can still be running.
func (rt *channelRuntime) closeStores() {
	if rt.keys != nil {
		rt.keys.Close()
	}
}

// running returns the runtime for a channel, or nil if not running.
func (m *Manager) running(id string) *channelRuntime {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.runtimes[id]
}

// Get returns a read-only handle on a channel, or nil if it is not running.
func (m *Manager) Get(id string) *Handle {
	rt := m.running(id)
	if rt == nil {
		return nil
	}
	return &Handle{rt: rt}
}

// StopAll stops every running channel and waits for all of them. Used on
// gateway shutdown.
//
// Same lock discipline as Stop: detach the runtimes under the lock, release it,
// then cancel and wait. Cancelling every channel before waiting on any of them
// makes shutdown take as long as the slowest channel rather than their sum.
func (m *Manager) StopAll() {
	m.operationGate.Lock()
	defer m.operationGate.Unlock()
	// Exports first: Shutdown fails the queued ones and the running one as
	// gateway_restarted. It must come before the runtimes leave the map, or
	// an Export starting in between finds no channel and ends as
	// channel_not_running, and before the channels are cancelled, or the
	// running one would see its channel stop first and end as
	// channel_stopped. Close below joins the worker, so their metadata is on
	// disk before StopAll returns. The job never takes the operation lock held
	// here and ends on the runner's own context, so this cannot deadlock.
	m.exports.Shutdown()
	m.mu.Lock()
	stopping := make(map[string]*channelRuntime, len(m.runtimes))
	for id, rt := range m.runtimes {
		stopping[id] = rt
		delete(m.runtimes, id)
	}
	m.mu.Unlock()

	for _, rt := range stopping {
		rt.cancel()
	}
	m.exports.Close()
	for id, rt := range stopping {
		rt.wg.Wait()
		rt.closeStores()
		slog.Info("channel stopped", "id", id)
	}
	m.usage.Stop()
}

// Presentations returns the generator that renders this manager's channels.
// The HTTP server serves live playlists through it too, so that what Delete
// forgets is what the server remembered.
func (m *Manager) Presentations() *presentation.Generator { return m.presentations }

// logHistory says at each launch what history the channel runs under and
// whether that is its own or the gateway's, so a default changed under
// inheriting channels is visible in the log.
func logHistory(id string, cfg Config, h gocfg.HistoryConfig) {
	if err := cfg.historyUnparsable(); err != nil {
		slog.Warn("channel's stored history does not parse; it keeps all its history until the setting is fixed",
			"id", id, "err", err)
	}
	slog.Info("channel history", "id", id, "history", string(h.History),
		"max_age", h.MaxAge, "max_bytes", h.MaxBytes, "inherited", cfg.History == "")
}
