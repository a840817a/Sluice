package channel

// Fetching into a VOD the segments a DASH decrypt channel withheld for want of
// a content key, once the key is added: a VOD ingests nothing, so nothing else
// would.

import (
	"context"
	"log/slog"

	"github.com/a840817a/sluice/internal/index"
)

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

// launchRefetch has the segments of repKeys that rt's VOD lacks fetched
// once rt is VOD (refetchIntoVOD). Like every goroutine of the runtime it
// is counted in rt.wg, so m.mu must be held with rt published.
func (m *Manager) launchRefetch(rt *channelRuntime, repKeys []string) {
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		ctx := lifecycleContext(rt)
		select {
		case <-rt.vodDone:
		case <-ctx.Done():
			return
		}
		m.refetchIntoVOD(ctx, rt, repKeys)
	}()
}

// refetchIntoVOD fetches the segments the VOD MPD lists for repKeys that
// are not on disk, through a pipeline built as the channel's ingest is but
// with no source, and then publishes the VOD again as the transition does:
// a VOD index rebuilt from disk, and the manifests saved from it. It holds
// the media gate throughout, so it is the only writer, as the transition
// is; two refetches run one after the other, and the second finds nothing
// left to fetch. Stop abandons it before the rebuild.
func (m *Manager) refetchIntoVOD(ctx context.Context, rt *channelRuntime, repKeys []string) {
	release, err := rt.media.hold(ctx)
	if err != nil {
		return
	}
	defer release()
	vodMPD := rt.vodMPD.Load()
	if rt.Mode() != ModeVOD || vodMPD == nil || rt.decrypt == nil {
		return
	}
	// The pipeline commits to an index rebuilt from disk with unbounded
	// rings, as a VOD's is, so nothing it stores pushes a stored segment out.
	cfg := rt.Config()
	cfg.IsVOD = true
	pl := newIngestPipeline(m.gwCfg, rt.ID, cfg, rt.decrypt)
	tasks := pl.watcher.Unstored(ctx, vodMPD, repKeys)
	if len(tasks) == 0 {
		return
	}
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
	rt.configMu.Unlock()
	a.writeOptional()
}
