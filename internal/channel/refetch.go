package channel

// Fetching into a VOD the segments a DASH decrypt channel withheld for want of
// a content key, once the key is added: a VOD ingests nothing, so nothing else
// would.

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/store"
)

// refetchQueue holds the representations a runtime is to fetch again into
// its VOD, so that keys added several times before or during one refetch
// cost one more refetch, not one each.
type refetchQueue struct {
	mu      sync.Mutex
	pending map[string]bool
	// running is set while a goroutine drains pending.
	running bool
}

// reofferer is what dashdecrypt.Registry.AddKeys calls rt back with: the
// representations worth fetching again now that their keys are held. A
// channel that still ingests offers them to its watcher (Rediscover). Once
// it is VOD, whatever of them is still missing is fetched into the VOD
// (launchRefetch), which also covers keys added while the VOD transition
// was stopping ingest. The caller holds rt.configMu, which the refetch
// takes after the media gate, so it only launches the refetch here.
func (m *Manager) reofferer(rt *channelRuntime) func(repKeys []string) {
	return func(repKeys []string) {
		if rt.watcher != nil {
			rt.watcher.Rediscover(repKeys)
		}
		m.mu.RLock()
		defer m.mu.RUnlock()
		// A runtime Stop already removed is not joined again: counting a
		// goroutine on it now could race its Wait.
		if m.runtimes[rt.ID] != rt {
			return
		}
		m.launchRefetch(rt, repKeys)
	}
}

// launchRefetch adds repKeys to what rt fetches again once it is VOD
// (refetchIntoVOD), and starts the goroutine that does so unless one is
// already waiting or running, which takes them on its next round. Like
// every goroutine of the runtime it is counted in rt.wg, so m.mu must be
// held with rt published.
func (m *Manager) launchRefetch(rt *channelRuntime, repKeys []string) {
	q := &rt.refetch
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		q.pending = make(map[string]bool)
	}
	for _, k := range repKeys {
		q.pending[k] = true
	}
	if q.running {
		return
	}
	q.running = true
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		ctx := lifecycleContext(rt)
		select {
		case <-rt.vodDone:
		case <-ctx.Done():
			return
		}
		for ctx.Err() == nil {
			q.mu.Lock()
			reps := slices.Sorted(maps.Keys(q.pending))
			clear(q.pending)
			if len(reps) == 0 {
				q.running = false
			}
			q.mu.Unlock()
			if len(reps) == 0 {
				return
			}
			m.refetchIntoVOD(ctx, rt, reps)
		}
	}()
}

// refetchIntoVOD fetches the segments the channel's last origin MPD lists
// for repKeys that are not on disk, through a pipeline built as the
// channel's ingest is but with no source, and then publishes the VOD again
// as the transition does: a VOD index rebuilt from disk, and the manifests
// saved from it. Only one runs at a time per runtime (launchRefetch), and
// Stop abandons it before the rebuild.
//
// What the VOD covers is what that MPD listed when the channel last
// planned it (Description.LiveAt): a static MPD lists the asset, and a
// dynamic one, a live channel moved to VOD, the segments up to the instant
// ingest stopped, never what its origin added since. Periods the VOD put
// back from saved copies (Description.VOD) are not fetched again: they
// left the origin's MPD before the VOD.
//
// A representation is done, and Registry.Refetched ends its withholding,
// only when everything listed for it is on disk; otherwise it stays
// retriable, and the next start tries once more. That start republishes
// even when nothing is left to fetch, so segments an earlier attempt
// stored before a Stop reach the saved manifests.
//
// The fetch runs without the media gate, which it takes only to rebuild
// and publish, as a conversion takes it only for its swap. Writing without
// it is safe because what it writes is apart from what the gate guards:
// the representations Registry.Retriable lists all belong to AdaptationSets
// stored clear, which no conversion rewrites, and an Export reads only the
// segments its VOD index named when it began, never a new file beside
// them; the VOD index it reads is replaced only under the gate.
func (m *Manager) refetchIntoVOD(ctx context.Context, rt *channelRuntime, repKeys []string) {
	desc := rt.description()
	if rt.Mode() != ModeVOD || desc == nil || rt.decrypt == nil {
		return
	}
	live, at := desc.Live(), desc.LiveAt()
	if live == nil {
		return
	}
	if live.Type == imdp.PresentationDynamic && at.IsZero() {
		slog.Warn("withheld segments not fetched: the instant the VOD's live MPD was planned at is unknown", "channel", rt.ID)
		return
	}
	// The pipeline commits to an index rebuilt from disk with unbounded
	// rings, as a VOD's is, so nothing it stores pushes a stored segment out.
	cfg := rt.Config()
	cfg.IsVOD = true
	pl := newIngestPipeline(m.gwCfg, rt.ID, cfg, rt.decrypt)
	tasks, unlisted := pl.watcher.Unstored(ctx, live, at, repKeys)
	if ctx.Err() != nil {
		return
	}
	if len(tasks) > 0 {
		slog.Info("fetching withheld segments into the VOD", "channel", rt.ID, "segments", len(tasks))
		poolCtx, poolCancel := context.WithCancel(ctx)
		defer poolCancel()
		in := newChannelIngest(func() {}, poolCancel, pl.broker, nil)
		in.launch(&rt.wg,
			func() { pl.pool.Run(poolCtx) },
			func() { pl.processor.Run(ctx, pl.pool) },
			func() {},
		)
		for _, t := range tasks {
			if !pl.broker.PushPreserving(ctx, t) {
				return
			}
		}
		if !in.AwaitDrain(ctx) || !in.Join(ctx) {
			return
		}
	}

	incomplete := make(map[string]bool, len(unlisted))
	for _, k := range unlisted {
		incomplete[k] = true
	}
	for _, t := range tasks {
		loc := store.RepLocation{DataDir: m.gwCfg.Store.DataDir, ChannelID: rt.ID,
			PeriodID: t.PeriodID, MediaType: t.MediaType, ASID: t.ASID, RepID: t.RepID}
		if !store.SegmentOnDisk(loc.Dir(), t.SegNo) {
			incomplete[t.RepKey()] = true
		}
	}
	done := slices.DeleteFunc(slices.Clone(repKeys), func(k string) bool { return incomplete[k] })
	if len(incomplete) > 0 {
		slog.Warn("withheld segments not all fetched into the VOD; the next start tries again",
			"channel", rt.ID, "representations", len(incomplete))
	}
	rt.decrypt.Refetched(done)
	if len(tasks) == 0 && len(done) == 0 {
		return
	}

	release, err := rt.media.hold(ctx)
	if err != nil {
		return
	}
	defer release()
	vodCI := index.NewChannelIndex(publishPolicy(cfg), index.Retention{})
	if err := index.RebuildFromDisk(vodCI, m.gwCfg.Store.DataDir, rt.ID); err != nil {
		// The VOD index already served stays: it is what was stored before.
		slog.Warn("VOD not rebuilt after fetching withheld segments", "channel", rt.ID, "err", err)
		return
	}
	rt.configMu.Lock()
	a, err := m.vod.capture(rt, vodCI)
	if err != nil {
		rt.configMu.Unlock()
		slog.Warn("VOD not republished after fetching withheld segments", "channel", rt.ID, "err", err)
		return
	}
	for _, w := range a.persistDASHManifests() {
		slog.Warn("VOD manifest rewrite after fetching withheld segments: "+w, "channel", rt.ID)
	}
	if a.originMPD != nil {
		rt.vodMPD.Store(a.originMPD)
	}
	rt.vodIndex.Store(vodCI)
	rt.Progress.SeedStored(storedSegments(vodCI))
	rt.configMu.Unlock()
	a.writeOptional()
}
