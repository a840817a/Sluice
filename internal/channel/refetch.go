package channel

// Fetching into a VOD the segments a DASH decrypt channel withheld for want of
// a content key, once the key is added: a VOD ingests nothing, so nothing else
// would.

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// refetchQueue coalesces the requests to fetch withheld segments into a
// runtime's VOD, so that keys added several times before or during one
// refetch cost one more refetch, not one each.
type refetchQueue struct {
	mu sync.Mutex
	// pending is set when a refetch is asked for that has not begun.
	pending bool
	// running is set while a goroutine drains pending.
	running bool
}

// reofferer is what dashdecrypt.Registry.AddKeys calls rt back with: the
// representations worth fetching again now that their keys are held. A
// channel that still ingests offers them to its watcher (Rediscover). Once
// it is VOD, the withheld segments whose keys are all held are fetched into
// the VOD (launchRefetch), which also covers keys added while the VOD
// transition was stopping ingest. The caller holds rt.configMu, which the
// refetch takes after the media gate, so it only launches the refetch here.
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
		m.launchRefetch(rt)
	}
}

// launchRefetch asks rt to fetch its withheld segments into its VOD once it
// is VOD (refetchIntoVOD), and starts the goroutine that does so unless one
// is already waiting or running, which then runs once more. Like every
// goroutine of the runtime it is counted in rt.wg, so m.mu must be held
// with rt published.
func (m *Manager) launchRefetch(rt *channelRuntime) {
	q := &rt.refetch
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pending = true
	if q.running {
		return
	}
	q.running = true
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		ctx := lifecycleContext(rt)
		select {
		case <-rt.vod.done():
		case <-ctx.Done():
			return
		}
		for ctx.Err() == nil {
			q.mu.Lock()
			again := q.pending
			q.pending = false
			if !again {
				q.running = false
			}
			q.mu.Unlock()
			if !again {
				return
			}
			m.refetchIntoVOD(ctx, rt)
		}
	}()
}

// refetchIntoVOD fetches the segments the channel recorded as withheld whose
// keys are now all held (dashdecrypt.Registry.Refetchable), through a
// pipeline built as the channel's ingest is but with no source, and then
// publishes the VOD again as the transition does: a VOD index rebuilt from
// disk, and the manifests saved from it. Only one runs at a time per
// runtime (launchRefetch), and Stop abandons it before the rebuild.
//
// Each segment's request is rebuilt from what was recorded of it and the
// origin MPD that described its period (dashingest.Description.Locate),
// with no deadline: nothing is planned, so a dynamic MPD's window and the
// time since it was read do not matter, and no segment the channel did not
// withhold is fetched. A segment missing for another reason, such as one
// the origin failed to serve while the channel ingested, is never fetched
// here, so the VOD gains only what it withheld.
//
// A segment leaves the record (Registry.Refetched) only once it is on disk
// and the VOD's manifests were saved naming it. One the origin fails to
// serve stays recorded, and the next start, or the next key added that a
// withheld segment needs, tries it once more. A segment already on disk is
// not fetched but is republished, which covers segments an earlier refetch
// stored before a Stop cut it short.
//
// The fetch runs without the media gate, which it takes only to rebuild
// and publish, as a conversion takes it only for its swap. Writing without
// it is safe because what it writes is apart from what the gate guards:
// withheld segments all belong to AdaptationSets stored clear, which no
// conversion rewrites, and an Export reads only the segments its VOD index
// named when it began, never a new file beside them; the VOD index it
// reads is replaced only under the gate.
func (m *Manager) refetchIntoVOD(ctx context.Context, rt *channelRuntime) {
	desc := rt.description()
	if rt.Mode() != ModeVOD || desc == nil || rt.decrypt == nil {
		return
	}
	withheld := rt.decrypt.Refetchable()
	if len(withheld) == 0 {
		return
	}
	cfg := rt.Config()
	// A channel whose index deleted what it aged out holds nothing of its
	// past before the oldest segment its VOD publishes; a segment withheld
	// back then would come back alone before a gap. Ingest drops such
	// records (Registry.SegmentStored, BoundWithheld); this drops what that
	// let through, such as a record a crash kept.
	if ret := pipeline.Retention(channelGatewayConfig(m.gwCfg, cfg)); ret.Bounded && ret.DeleteExpired {
		if vodCI := rt.VODIndex(); vodCI != nil {
			var outside, skipped []*queue.SegmentTask
			withheld, outside, skipped = beforeVOD(withheld, vodCI.Snapshot(), rt.decrypt.MediaSpan)
			if len(skipped) > 0 {
				slog.Info("withheld segments of periods the VOD holds nothing of left recorded, not fetched", "channel", rt.ID, "segments", len(skipped))
			}
			if len(outside) > 0 {
				slog.Info("withheld segments older than the VOD dropped", "channel", rt.ID, "segments", len(outside))
				rt.decrypt.Refetched(outside)
			}
		}
	}
	onDisk := func(t *queue.SegmentTask) bool {
		loc := store.RepLocation{DataDir: m.gwCfg.Store.DataDir, ChannelID: rt.ID,
			PeriodID: t.PeriodID, MediaType: t.MediaType, ASID: t.ASID, RepID: t.RepID}
		return store.SegmentOnDisk(loc.Dir(), t.SegNo)
	}
	var missing []*queue.SegmentTask
	for _, t := range withheld {
		if !onDisk(t) {
			missing = append(missing, t)
		}
	}
	tasks, unlocated := desc.Locate(cfg.SourceURL, missing)
	if len(unlocated) > 0 {
		slog.Warn("withheld segments not fetched: no origin MPD describes them", "channel", rt.ID, "segments", len(unlocated))
	}
	if len(tasks) > 0 {
		slog.Info("fetching withheld segments into the VOD", "channel", rt.ID, "segments", len(tasks))
		// The pipeline commits to an index rebuilt from disk with unbounded
		// rings, as a VOD's is, so nothing it stores pushes a stored segment
		// out.
		cfg.IsVOD = true
		pl := newIngestPipeline(m.gwCfg, rt.ID, cfg, rt.decrypt)
		// What it stores stays recorded until the VOD is republished.
		pl.processor.SetProtection(pipeline.DASHDecryptRefetch(rt.decrypt))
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

	var stored []*queue.SegmentTask
	for _, t := range withheld {
		if onDisk(t) {
			stored = append(stored, t)
		}
	}
	if len(stored) < len(withheld) {
		slog.Warn("withheld segments not all fetched into the VOD; the next start or a key a withheld segment needs tries again",
			"channel", rt.ID, "missing", len(withheld)-len(stored))
	}
	if len(stored) == 0 {
		return
	}
	if m.republishVOD(ctx, rt) {
		rt.decrypt.Refetched(stored)
	}
}

// beforeVOD splits withheld into the segments a VOD can hold and those it
// cannot, by media time, as span reports it (Registry.MediaSpan). Of a
// period, the VOD holds what it publishes, of any AdaptationSet, and what
// adjoins that, directly or through other withheld segments of the period:
// a segment withheld before the first one stored, up to the end, or in a
// gap. One that ends before that run starts is a block the channel had
// already let go of, which would come back alone before a gap. A segment
// whose time was not recorded is kept, and so is one whose duration was
// not (end == start): its end is unknown, so it cannot be judged to
// adjoin, and dropping it would lose a segment that does.
//
// A period the VOD publishes nothing of cannot be judged, so its segments
// are neither: they are skipped, not fetched, since they would come back
// as a period of withheld segments alone, but stay recorded. Only the
// index letting the period go ends them (Registry.SegmentStored).
func beforeVOD(withheld []*queue.SegmentTask, snap index.Snapshot, span func(*queue.SegmentTask) (start, end float64, ok bool)) (inside, outside, skipped []*queue.SegmentTask) {
	// A segment adjoins the next if it ends this close before it starts:
	// track clocks and segment durations do not line up to the sample.
	const slack = 0.5
	first := make(map[string]float64)
	snap.ForEachRep(func(ref index.RepRef, published []index.SegmentState) {
		for _, s := range published {
			if v, ok := first[ref.PeriodID]; !ok || s.StartSec() < v {
				first[ref.PeriodID] = s.StartSec()
			}
		}
	})
	type timed struct {
		t          *queue.SegmentTask
		start, end float64
	}
	byPeriod := make(map[string][]timed)
	for _, t := range withheld {
		start, end, ok := span(t)
		if !ok || end <= start {
			inside = append(inside, t)
			continue
		}
		byPeriod[t.PeriodID] = append(byPeriod[t.PeriodID], timed{t, start, end})
	}
	for p, ts := range byPeriod {
		frontier, held := first[p]
		if !held {
			for _, x := range ts {
				skipped = append(skipped, x.t)
			}
			continue
		}
		// Latest first, so each kept segment can carry the run back.
		slices.SortFunc(ts, func(a, b timed) int { return cmp.Compare(b.start, a.start) })
		for _, x := range ts {
			if x.end+slack >= frontier {
				inside = append(inside, x.t)
				frontier = min(frontier, x.start)
			} else {
				outside = append(outside, x.t)
			}
		}
	}
	byTask := func(a, b *queue.SegmentTask) int {
		if c := strings.Compare(a.RepKey(), b.RepKey()); c != 0 {
			return c
		}
		return cmp.Compare(a.SegNo, b.SegNo)
	}
	slices.SortFunc(inside, byTask)
	slices.SortFunc(outside, byTask)
	slices.SortFunc(skipped, byTask)
	return inside, outside, skipped
}

// republishVOD publishes rt's VOD again from what is on disk, as the VOD
// transition does: it rebuilds the VOD index and saves the DASH manifests
// from it, under the media gate, then writes the local playlists. It
// reports whether the VOD now serves and its saved manifests name every
// stored segment; on false the VOD served before stays, or is served
// without the manifests saved, and the reason is logged.
func (m *Manager) republishVOD(ctx context.Context, rt *channelRuntime) bool {
	release, err := rt.media.hold(ctx)
	if err != nil {
		return false
	}
	defer release()
	vodCI, err := rebuildVODIndex(m.gwCfg.Store.DataDir, rt.ID, rt.Config())
	if err != nil {
		// The VOD index already served stays: it is what was stored before.
		slog.Warn("VOD not rebuilt after fetching withheld segments", "channel", rt.ID, "err", err)
		return false
	}
	rt.configMu.Lock()
	a, err := m.vod.capture(rt, vodCI)
	if err != nil {
		rt.configMu.Unlock()
		slog.Warn("VOD not republished after fetching withheld segments", "channel", rt.ID, "err", err)
		return false
	}
	warnings := a.persistDASHManifests()
	manifests := append(a.periodWarnings, warnings...)
	for _, w := range manifests {
		slog.Warn("VOD manifest rewrite after fetching withheld segments: "+w, "channel", rt.ID)
	}
	rt.vod.recordWarnings(manifestWarnings, manifests)
	if a.originMPD != nil {
		rt.vod.setMPD(a.originMPD)
	}
	rt.vod.setIndex(vodCI)
	stored := storedSegments(vodCI)
	rt.Progress.SeedStored(stored)
	// enterVOD may have taken the stored count as the total, so the segments
	// fetched since must raise it. The largest value wins, so a total the
	// source declared is untouched unless it was below what is stored.
	rt.Progress.SetExpectedTotal(stored)
	rt.configMu.Unlock()
	a.writeOptional()
	return len(warnings) == 0
}
