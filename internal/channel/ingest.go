package channel

// Assembling a channel's ingest machinery: what gets built, from which config,
// and in what order.

import (
	"cmp"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/dashingest"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/hlsingest"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/progress"
	"github.com/a840817a/sluice/internal/queue"
)

// ingestPipeline is everything one channel needs to ingest: the index segments
// land in, the queue that holds discovered work, the pool that fetches it, the
// processor that commits it, the counters they feed, and the source that
// discovers it in the first place.
//
// Building it is a single step so that "what a running channel is made of" is
// one thing to read rather than four phases spread across the Manager. What it
// deliberately does NOT own is the channel's lifecycle: starting the goroutines,
// supervising the source and transitioning to VOD stay with the Manager, which
// is what actually makes those decisions.
type ingestPipeline struct {
	index   *index.ChannelIndex
	headers *fetch.AtomicHeaders
	// fetchStore fetches and stores what the source discovers. Its origin
	// makes every request for the channel's video: the source, the fetch
	// pool and the key cache share it.
	fetchStore
	progress *progress.Counters

	// The ingest driver for this channel's protocol. Exactly one of watcher and
	// hls is non-nil, and source is whichever it is; keys exists only for HLS.
	source  Source
	watcher *dashingest.Watcher
	hls     *hlsingest.Watcher
	keys    *hlskey.Cache
	// decrypt exists only for a DASH channel in key mode decrypt.
	decrypt *dashdecrypt.Registry
	// history is the history the pipeline was built for, resolved once here;
	// the runtime keeps it and everything downstream reads it.
	history gocfg.HistoryConfig
}

// fetchStore is the machinery that fetches a channel's segment tasks from
// the origin and stores them into an index: the queue, the fetch pool and
// the processor. It has no source; what is pushed onto its broker is all
// it fetches.
type fetchStore struct {
	origin    *fetch.Origin
	broker    *queue.Broker
	pool      *fetch.Pool
	processor *pipeline.Processor
}

// newFetchStore builds a fetchStore for channel id that stores into ci and
// sends headers with every request. It sets no protection and no progress:
// those are its caller's.
func newFetchStore(chGwCfg gocfg.Config, id string, ci *index.ChannelIndex, headers *fetch.AtomicHeaders) fetchStore {
	broker := queue.NewBroker(cmp.Or(chGwCfg.Worker.QueueSize, gocfg.DefaultQueueSize))
	// Every request for the channel's video carries its headers and the
	// gateway auth header, whatever host it goes to, except the sensitive
	// headers Go's client drops on a cross-domain redirect (ADR-0009).
	origin := fetch.NewOrigin(headers, chGwCfg.Origin.AuthHeader, chGwCfg.Origin.AuthValue)
	fetcher := fetch.NewFetcher(nil, origin, chGwCfg.Worker.MaxSegmentBytes, chGwCfg.Worker.SegmentTimeout)
	return fetchStore{
		origin:    origin,
		broker:    broker,
		pool:      fetch.NewPool(fetcher, broker, chGwCfg.Worker.FetchWorkers),
		processor: pipeline.NewProcessor(chGwCfg, id, ci, broker),
	}
}

// fetchAll pushes tasks onto f's broker, waits until every one reached a
// terminal state, then stops the pool and waits for the pool and the
// processor to exit. Its goroutines are counted in wg. It returns false if
// ctx ended first.
//
// The pool runs under a child of ctx that fetchAll cancels to stop it. The
// processor runs under ctx and is not cancelled: it finishes its last
// result and exits once the pool has stopped.
func (f fetchStore) fetchAll(ctx context.Context, wg *sync.WaitGroup, tasks []*queue.SegmentTask) bool {
	poolCtx, poolCancel := context.WithCancel(ctx)
	defer poolCancel()
	// running is not wg: the caller may itself be counted there, so waiting
	// on wg would deadlock.
	var running sync.WaitGroup
	running.Add(2)
	exited := make(chan struct{})
	wg.Add(3)
	go func() { defer wg.Done(); defer running.Done(); f.pool.Run(poolCtx) }()
	go func() { defer wg.Done(); defer running.Done(); f.processor.Run(ctx, f.pool) }()
	go func() { defer wg.Done(); running.Wait(); close(exited) }()

	for _, t := range tasks {
		if !f.broker.PushPreserving(ctx, t) {
			return false
		}
	}
	if !awaitIdle(ctx, f.broker) {
		return false
	}
	poolCancel()
	select {
	case <-exited:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// resolveHistory is the history a channel runs under: its own, or the
// gateway's when it sets none, with an unset mode read as all (a gateway
// config that did not come through Load has none).
func resolveHistory(gwCfg gocfg.Config, cfg Config) gocfg.HistoryConfig {
	h := cfg.EffectiveHistory(gwCfg.Store.HistoryConfig)
	if h.History == "" {
		h.History = gocfg.HistoryAll
	}
	return h
}

// channelGatewayConfig merges gateway defaults with this channel's settings.
//
// The result is a copy: several fields are per-channel only (marked yaml:"-" on
// the config type) and exist so downstream constructors can read one config
// instead of a config plus a scattering of overrides.
func channelGatewayConfig(gwCfg gocfg.Config, cfg Config) gocfg.Config {
	chGwCfg := gwCfg
	chGwCfg.Origin.SourceURL = cfg.SourceURL
	chGwCfg.Store.HistoryConfig = resolveHistory(gwCfg, cfg)
	return chGwCfg
}

// publishPolicy is when the channel's index makes a committed segment visible.
// HLS tracks are independent media playlists the player aligns itself, so an
// HLS channel publishes each segment directly; a DASH MPD must present
// time-aligned tracks, so a DASH channel gates on the A/V barrier. Every index
// built for the channel uses it, so a rebuild shows what the live index did.
func publishPolicy(cfg Config) index.PublishPolicy {
	if cfg.IsHLS() {
		return index.PublishImmediately
	}
	return index.PublishAVBarrier
}

// rebuildVODIndex rebuilds channel id's VOD index from disk. Its rings are
// unbounded, so a VOD covers the whole recorded history rather than just
// what the live ring still held. fMP4 timing comes from each segment's tfdt
// box, and MPEG-TS and WebVTT timing from the per-representation sidecar, so
// every format reconstructs fully. On error the index holds what the rebuild
// read before it failed.
func rebuildVODIndex(dataDir, id string, cfg Config) (*index.ChannelIndex, error) {
	ci := index.NewChannelIndex(publishPolicy(cfg), index.Retention{})
	return ci, index.RebuildFromDisk(ci, dataDir, id)
}

// restoreIndex rebuilds the channel's segment index from what is already on
// disk, so a restart resumes instead of re-fetching.
//
// A rebuild failure is logged and not returned: an empty index means the
// channel re-ingests, which is recoverable, whereas refusing to start leaves it
// down until someone intervenes.
func restoreIndex(chGwCfg gocfg.Config, id string, cfg Config) *index.ChannelIndex {
	if cfg.IsVOD {
		ci, err := rebuildVODIndex(chGwCfg.Store.DataDir, id, cfg)
		if err != nil {
			slog.Warn("VOD disk rebuild failed", "channel", id, "err", err)
		}
		return ci
	}
	// The rebuilt index is the one the processor commits to, so it keeps what
	// the channel's live retention says.
	ci := index.NewChannelIndex(publishPolicy(cfg), pipeline.Retention(chGwCfg))
	if err := index.RebuildFromDisk(ci, chGwCfg.Store.DataDir, id); err != nil {
		slog.Warn("disk rebuild failed", "channel", id, "err", err)
	}
	return ci
}

// newIngestPipeline builds everything a channel needs to ingest: the restored
// index, the queue, the worker pool, the processor, the counters, and the
// source that drives them.
//
// It is one function rather than a sequence of steps on the Manager because the
// order inside it carries meaning that a reader should not have to reassemble
// from four call sites: the index is restored before the processor is built, so
// the processor is handed the restored index and the progress counters are
// seeded from it, and the source is attached last because it configures the
// processor it is handed.
func newIngestPipeline(gwCfg gocfg.Config, id string, cfg Config, decrypt *dashdecrypt.Registry) *ingestPipeline {
	// One config from here down. The merged copy differs from the gateway's only
	// in the fields this channel overrides, so passing both would be two names
	// for the same values and an invitation to read the wrong one.
	chGwCfg := channelGatewayConfig(gwCfg, cfg)
	ci := restoreIndex(chGwCfg, id, cfg)

	// One provider shared by the fetcher, the watcher and the key cache, so a
	// credential rotation applied via UpdateConfig reaches all three at once.
	headers := fetch.NewAtomicHeaders(HeaderMap(cfg.FetchHeaders))
	fs := newFetchStore(chGwCfg, id, ci, headers)

	// Progress counts from this start onwards, so the segments the rebuild
	// restored from disk are seeded in rather than re-counted as fresh work.
	// They are seeded without throughput samples: they were not fetched during
	// this run, and treating them as such would render an absurd rate and ETA.
	prog := progress.New()
	prog.SeedStored(storedSegments(ci))
	fs.processor.SetProgress(prog)

	p := &ingestPipeline{
		index:      ci,
		headers:    headers,
		fetchStore: fs,
		progress:   prog,
		decrypt:    decrypt,
		history:    chGwCfg.Store.HistoryConfig,
	}
	p.attachSource(id, cfg, chGwCfg)
	return p
}

// attachSource picks the ingest driver for this channel's source protocol.
// Both feed the same broker, processor, store and index; only discovery and the
// publish rule differ.
//
// It fills in the pipeline rather than a channelRuntime, so a channelRuntime
// is built once, complete, instead of being mutated into shape after
// construction.
func (p *ingestPipeline) attachSource(id string, cfg Config, chGwCfg gocfg.Config) {
	if !cfg.IsHLS() {
		w := dashingest.NewWatcher(chGwCfg, id, p.origin, p.index, p.broker)
		w.SetProgress(p.progress)
		p.watcher = w
		p.source = dashSource{w}
		if p.decrypt != nil {
			p.processor.SetProtection(pipeline.DASHDecrypt(p.decrypt))
			// Conversions wait for the MPD to know every representation.
			w.OnFirstMPD(p.decrypt.Reconsider)
		}
		return
	}

	hw := hlsingest.NewWatcher(chGwCfg, id, cfg.SourceURL, p.origin,
		hlsingest.SourceStatePath(chGwCfg.Store.DataDir, id), p.index, p.broker)
	hw.SetProgress(p.progress)
	p.hls = hw

	// One key cache per channel, shared by decrypt-on-ingest and the key proxy,
	// so a key is fetched from the key server at most once. Both modes persist
	// keys to disk (ADR-0003), so playback and re-ingest survive the key server
	// going away; decrypt channels still never serve keys to players.
	p.keys = hlskey.NewCache(nil, p.origin, hlskey.KeyStorePath(chGwCfg.Store.DataDir, id))
	p.source = hlsSource{w: hw, keys: p.keys}
	if cfg.DecryptOnIngest() {
		p.processor.SetProtection(pipeline.HLSDecrypt(p.keys))
	} else {
		p.processor.SetProtection(pipeline.HLSPassthrough(p.keys))
	}
}

// withheldSafetyCap is how many withheld segments a bounded registry keeps
// per representation at most (dashdecrypt.Open). It is not
// what bounds the record: the index's retention is. Withheld segments commit
// nothing, so while every AdaptationSet of a period lacks its key, nothing
// pushes the stored segments before the run out of the ring and nothing
// expires by time; the VOD then holds those segments, and the record must
// hold the whole run after them, however long it is, or the VOD has a hole.
// The cap only stops decrypt.json from growing without bound in a stall
// that never ends.
const withheldSafetyCap = 10 * index.LiveRingCapacity

// withheldBound is the bound a channel under ret opens its decrypt registry
// with (dashdecrypt.Open): withheldSafetyCap for one whose index deletes
// what it ages out, which never holds those segments in its VOD, so its
// withheld record need not outlive them; 0, unbounded, otherwise. Limited
// history is 0 too: its VOD holds every segment its trims have not removed,
// so a withheld block that does not adjoin the VOD's start is still wanted.
// Its registry trims by retention instead (TrimByRetainedSince), which
// drops nothing until the index has trimmed something.
func withheldBound(ret index.Retention) int {
	if ret.Bounded && ret.DeleteExpired {
		return withheldSafetyCap
	}
	return 0
}

// openDecryptRegistry opens a DASH decrypt channel's registry with its
// stored content keys. It runs before the index is restored and before any
// ingest, so the index sees whole AdaptationSet directories and no media is
// stored before the registry knows what is decrypted. Its error is a
// conversion a crash interrupted that cannot be finished or undone.
func openDecryptRegistry(gwCfg gocfg.Config, id string, cfg Config) (*dashdecrypt.Registry, error) {
	keys, err := cfg.ContentKeySet()
	if err != nil {
		slog.Error("stored content keys unusable; decrypting nothing", "channel", id, "err", err)
		keys = cenc.KeySet{}
	}
	ret := pipeline.Retention(channelGatewayConfig(gwCfg, cfg))
	var opts []dashdecrypt.OpenOption
	if ret.Trims {
		opts = append(opts, dashdecrypt.TrimByRetainedSince())
	}
	return dashdecrypt.Open(gwCfg.Store.DataDir, id, keys, withheldBound(ret), opts...)
}

// ingestControl is the VOD transition's seam onto a channel's ingest: the three
// steps that bring it to rest, in the order the transition calls them.
//
// Each step is idempotent, because a retried transition runs all three again
// against ingest that an earlier attempt already brought to rest. Each returns
// false when ctx ends first, which is how Stop abandons a transition that has
// not reached publication.
type ingestControl interface {
	// StopAdmission stops the source from admitting new work and waits for it
	// to exit. It returns the last MPD the source observed (nil for HLS), read
	// only after the source exited so it reflects the final poll.
	StopAdmission(ctx context.Context) (finalMPD *imdp.ParsedMPD, ok bool)
	// AwaitDrain waits until every task already admitted, including any retry
	// the processor requeues, has reached a terminal state.
	AwaitDrain(ctx context.Context) bool
	// Join stops the fetch pool and waits for the pool and the processor to
	// exit. The processor is not cancelled: it finishes its last result and
	// waits for key warming, so a passthrough key cache is not abandoned just
	// before the VOD needs to serve it offline.
	Join(ctx context.Context) bool
}

// drainCheckInterval is how often a channel whose source has finished is polled
// for the pipeline going idle. It can be short because Broker.Idle answers the
// question exactly: it used to be two seconds, which was not a poll interval so
// much as a grace period long enough for in-flight segments to land before an
// empty queue was mistaken for a finished ingest.
const drainCheckInterval = 100 * time.Millisecond

// channelIngest is the production ingestControl: the cancel functions and exit
// signals of a running channel's source and pipeline. launch runs the
// goroutines the signals describe and closes each one when they exit, and
// rest closes them for a runtime that never runs those goroutines.
type channelIngest struct {
	sourceCancel context.CancelFunc
	poolCancel   context.CancelFunc
	sourceDone   chan struct{} // closed after Source.Run has returned for good
	pipelineDone chan struct{} // closed after the pool and processor have exited
	broker       *queue.Broker
	parsedMPD    func() *imdp.ParsedMPD
}

func newChannelIngest(sourceCancel, poolCancel context.CancelFunc, broker *queue.Broker, parsedMPD func() *imdp.ParsedMPD) *channelIngest {
	return &channelIngest{
		sourceCancel: sourceCancel,
		poolCancel:   poolCancel,
		sourceDone:   make(chan struct{}),
		pipelineDone: make(chan struct{}),
		broker:       broker,
		parsedMPD:    parsedMPD,
	}
}

// launch runs the channel's ingest, counting every goroutine in wg: the fetch
// pool and the processor, whose exit closes pipelineDone, and the source,
// whose exit closes sourceDone. Each function must return once the context it
// was started under ends; they receive none here, because the caller built
// those contexts along with the cancel functions this ingest holds.
func (c *channelIngest) launch(wg *sync.WaitGroup, runPool, runProcessor, runSource func()) {
	// pipeline lets the VOD transition join just the pool and processor. It
	// must not be wg: the transition itself is counted there, so waiting on
	// it would make a Stop racing a VOD transition deadlock.
	var pipeline sync.WaitGroup
	pipeline.Add(2)
	wg.Add(4)
	go func() { defer wg.Done(); defer pipeline.Done(); runPool() }()
	go func() { defer wg.Done(); defer pipeline.Done(); runProcessor() }()
	go func() { defer wg.Done(); defer close(c.sourceDone); runSource() }()
	go func() {
		defer wg.Done()
		pipeline.Wait()
		close(c.pipelineDone)
	}()
}

// rest marks an ingest that is never launched, that of a runtime started in
// VOD or VOD failed, as already stopped, so a VOD transition retried on that
// runtime quiesces at once.
func (c *channelIngest) rest() {
	close(c.sourceDone)
	close(c.pipelineDone)
}

func (c *channelIngest) StopAdmission(ctx context.Context) (*imdp.ParsedMPD, bool) {
	c.sourceCancel()
	select {
	case <-c.sourceDone:
	case <-ctx.Done():
		return nil, false
	}
	return c.parsedMPD(), ctx.Err() == nil
}

// AwaitDrain polls the broker for idleness. An idle broker is stronger than an
// empty queue: it also excludes a fetch, result, or write still in flight.
func (c *channelIngest) AwaitDrain(ctx context.Context) bool {
	return awaitIdle(ctx, c.broker)
}

// awaitIdle polls broker every drainCheckInterval until it is idle, and
// reports whether it got there before ctx ended.
func awaitIdle(ctx context.Context, broker *queue.Broker) bool {
	ticker := time.NewTicker(drainCheckInterval)
	defer ticker.Stop()
	for {
		if broker.Idle() {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// Join waits on pipelineDone rather than the runtime's WaitGroup: the VOD
// transition is itself counted there, so waiting on it would deadlock.
func (c *channelIngest) Join(ctx context.Context) bool {
	c.poolCancel()
	select {
	case <-c.pipelineDone:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// launchIngest starts the channel's goroutines: its ingest — the fetch pool,
// the processor, and the supervisor that keeps the source running — the
// watch for a finished origin, which lives as long as the source does, and a
// limited channel's history trimmer, which lives as long as the runtime.
//
// Every goroutine is counted in rt.wg, which is what lets Stop join them rather
// than merely cancel them — see Stop for why that matters.
func (m *Manager) launchIngest(sourceCtx, poolCtx, processorCtx context.Context, rt *channelRuntime, cfg Config, pl *ingestPipeline, ingest *channelIngest) {
	ingest.launch(&rt.wg,
		func() { pl.pool.Run(poolCtx) },
		func() { pl.processor.Run(processorCtx, pl.pool) },
		func() { m.superviseSource(sourceCtx, rt) },
	)
	rt.wg.Add(1)
	go func() { defer rt.wg.Done(); m.awaitStaticOrigin(sourceCtx, rt) }()
	if rt.trimmer != nil {
		rt.wg.Add(1)
		go func() { defer rt.wg.Done(); rt.trimmer.run(processorCtx) }()
	}
}

// staticOriginPollInterval is how often a running channel is asked whether
// its origin turned out to be a finished asset.
const staticOriginPollInterval = time.Second

// awaitStaticOrigin moves a channel into ModeStaticIngesting as soon as the
// watcher has seen that the origin is a finished asset.
//
// superviseSource also sets that mode, but only once the source returns, and
// the two used to be the same instant: enumeration was a tight push loop that
// returned in milliseconds. A paced producer does not return until every
// segment it named has been queued, which for an asset much larger than the
// queue is most of the way through the download — so the channel spent that
// whole time reporting itself as live, and the admin page showed LIVE for an
// asset that was plainly being fetched.
//
// This only promotes; the transition itself still waits for the source to
// return and the pipeline to drain, because that is what says the work is done.
// A channel whose auto-VOD is suppressed is left alone, matching the same
// exemption in superviseSource.
//
// It stops once a run of the source has returned with the origin finished.
// The source's answer is then that run's until the origin is read again, and
// promoting on it leaves a channel static ingesting whose origin has gone
// back to live: a restored channel waits between runs, and a segment stored
// during the wait lifts its suppression. superviseSource promotes instead,
// when the next run returns.
func (m *Manager) awaitStaticOrigin(ctx context.Context, rt *channelRuntime) {
	ticker := time.NewTicker(staticOriginPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			visible := staticIngestVisible(rt.Source.FinishedAsset(), rt.autoVODAllowed())
			// Read after autoVODAllowed, which superviseSource reads after
			// setting this: a promotion that slips in as a run returns is one
			// superviseSource then finds allowed too, and completes.
			if rt.finishedRunReturned.Load() {
				return
			}
			if !visible {
				continue
			}
			if _, ok := rt.modes.PromoteStatic(); ok {
				rt.setStaticIngestStart(time.Now())
				slog.Info("origin is a finished asset, ingesting", "channel", rt.ID)
			}
			return
		}
	}
}

// staticIngestVisible reports whether a live channel should already be shown as
// ingesting a finished asset: the origin has said so, and this channel is not
// one whose auto-VOD was deliberately suppressed.
func staticIngestVisible(originFinished, autoVODAllowed bool) bool {
	return originFinished && autoVODAllowed
}

// superviseSource runs the channel's source, restarting it with backoff until
// the context is cancelled or ingestion completes.
func (m *Manager) superviseSource(ctx context.Context, rt *channelRuntime) {
	backoff := 2 * time.Second
	for {
		err := rt.Source.Run(ctx)
		// Before anything reads autoVODAllowed: see awaitStaticOrigin.
		if rt.Source.FinishedAsset() {
			rt.finishedRunReturned.Store(true)
		}
		if err == nil {
			// A cancellation-aware source can race the manual transition and
			// return nil after its context has been cancelled. That is not an
			// end-of-stream signal, and in particular must not overwrite the
			// mode the manual path already claimed.
			if ctx.Err() != nil {
				return
			}
			// Source returned cleanly: ingestion is complete — a static MPD, or
			// an HLS playlist that reached EXT-X-ENDLIST. Enter StaticIngesting
			// mode and wait for the broker to drain before doing the full VOD
			// transition.
			//
			// Unless this channel was just restored to live, in which case the
			// origin is expected to still be finished: fall through to the
			// backoff and keep re-running the source, so that a stream which
			// does come back is picked up (and lifts the suppression) instead
			// of the restore being undone within seconds.
			if !rt.autoVODAllowed() {
				slog.Info("source completed while auto-VOD is suppressed, waiting for origin to resume",
					"channel", rt.ID, "backoff", backoff)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 60*time.Second {
					backoff *= 2
				}
				continue
			}
			// awaitStaticOrigin may have promoted the channel already.
			if from, ok := rt.modes.PromoteStatic(); ok || from == ModeStaticIngesting {
				if rt.StaticIngestStartTime().IsZero() {
					rt.setStaticIngestStart(time.Now())
				}
				rt.wg.Add(1)
				go func() {
					defer rt.wg.Done()
					m.awaitStaticIngestComplete(rt)
				}()
			}
			return
		}
		if err == context.Canceled {
			return
		}
		slog.Error("watcher stopped, restarting", "channel", rt.ID, "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}
