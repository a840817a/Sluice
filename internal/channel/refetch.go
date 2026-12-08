package channel

// Fetching into a VOD the segments a DASH decrypt channel withheld for want of
// a content key, once the key is added: a VOD ingests nothing, so nothing else
// would.

import (
	"context"
	"log/slog"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// fetchBack fetches withheld segments into rt's VOD: the dashdecrypt.Hooks
// FetchBack of rt's registry, whose refetch hands it the segments the
// channel recorded as withheld whose keys are now all held and that its VOD
// can hold, once rt serves its VOD and again each time keys are added
// (dashdecrypt.Registry.Run). It fetches them through a fetchStore, the
// fetch pool and processor of the channel's ingest without its source, and
// then publishes the VOD again (publishVOD, publishRefetched): a VOD index
// rebuilt from disk, and the manifests saved from it. The registry runs one
// at a time per runtime, and Stop abandons it before the rebuild.
//
// Each segment's request is rebuilt from what was recorded of it and the
// origin MPD that described its period (dashingest.Description.Locate),
// with no deadline: nothing is planned, so a dynamic MPD's window and the
// time since it was read do not matter, and no segment the channel did not
// withhold is fetched. A segment missing for another reason, such as one
// the origin failed to serve while the channel ingested, is never fetched
// here, so the VOD gains only what it withheld.
//
// It returns the segments of withheld that are on disk once the VOD's
// manifests were saved naming them, and nil when the republish was not
// whole or did not run; only those the registry drops from its record.
// One the origin fails to serve stays recorded, and the next start, or the
// next key added, tries it once more. A segment already on disk is not
// fetched but is republished, which covers segments an earlier refetch
// stored before a Stop cut it short.
//
// The fetch runs without the media gate, which it takes only to rebuild
// and publish, as a conversion takes it only for its swap. Writing without
// it is safe because what it writes is apart from what the gate guards:
// withheld segments all belong to AdaptationSets stored clear, which no
// conversion rewrites, and an Export reads only the segments its VOD index
// named when it began, never a new file beside them; the VOD index it
// reads is replaced only under the gate.
func (m *Manager) fetchBack(ctx context.Context, rt *channelRuntime, withheld []*queue.SegmentTask) []*queue.SegmentTask {
	desc := rt.description()
	if rt.Mode() != ModeVOD || desc == nil || rt.decrypt == nil {
		return nil
	}
	cfg := rt.Config()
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
		// It commits to an empty index with unbounded rings, which nothing
		// reads afterwards: publishVOD rebuilds the VOD index from disk.
		// Every withheld segment belongs to an AdaptationSet the registry
		// already decided, so the processor needs no stored segment in it.
		ci := index.NewChannelIndex(publishPolicy(cfg), index.Retention{})
		fs := newFetchStore(channelGatewayConfig(m.gwCfg, cfg), rt.ID, ci, rt.headers)
		// What it stores stays recorded until the VOD is republished.
		fs.processor.SetProtection(pipeline.DASHDecryptRefetch(rt.decrypt))
		fs.processor.SetUsage(m.usage.Meter(rt.ID))
		if !fs.fetchAll(ctx, &rt.wg, tasks) {
			return nil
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
		return nil
	}
	if _, whole := m.publishVOD(ctx, rt, publishRefetched); !whole {
		return nil
	}
	return stored
}

// vodStarts returns, for each period snap publishes a segment of, the
// earliest start of any of them, of any AdaptationSet, in seconds of the
// track clock the index times segments by: what the refetch of
// dashdecrypt.Registry.Run judges the withheld segments against
// (Hooks.VODStarts).
func vodStarts(snap index.Snapshot) map[string]float64 {
	first := make(map[string]float64)
	snap.ForEachRep(func(ref index.RepRef, published []index.SegmentState) {
		for _, s := range published {
			if v, ok := first[ref.PeriodID]; !ok || s.StartSec() < v {
				first[ref.PeriodID] = s.StartSec()
			}
		}
	})
	return first
}
