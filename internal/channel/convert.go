package channel

// Converting the AdaptationSets a DASH decrypt channel stored as ciphertext
// once it holds their keys: keys added later, or found at start.

import (
	"context"

	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/queue"
)

// launchDecrypt starts the background work of rt's decrypt registry, its
// converter, the writer of its withheld segments and its refetch
// (dashdecrypt.Registry.Run), if rt decrypts. Like every goroutine of the
// runtime it is counted in rt.wg, so m.mu must be held with rt published.
// A VOD channel's saved manifest is rewritten after each AdaptationSet it
// converts. Segments withheld for keys that are held, whether added while
// the channel was stopped, while it ingested or once it is VOD, are fetched
// into the VOD once it serves one (fetchBack): at once for a VOD, after
// its transition otherwise.
func (m *Manager) launchDecrypt(ctx context.Context, rt *channelRuntime) {
	if rt.decrypt == nil {
		return
	}
	rt.wg.Add(1)
	go func() {
		defer rt.wg.Done()
		rt.decrypt.Run(ctx, dashdecrypt.Hooks{
			Listed:    rt.listedReps,
			Exclusive: rt.media.exclusive,
			Settled: func(_ dashdecrypt.ASKey, err error) {
				if err == nil {
					m.afterConversion(rt)
				}
				m.usage.Request(rt.ID)
			},
			VODServed: rt.vod.done(),
			VODStarts: func() map[string]float64 {
				vodCI := rt.VODIndex()
				if vodCI == nil {
					return nil
				}
				return vodStarts(vodCI.Snapshot())
			},
			FetchBack: func(ctx context.Context, tasks []*queue.SegmentTask) []*queue.SegmentTask {
				return m.fetchBack(ctx, rt, tasks)
			},
		})
	}()
}

// listedReps lists the representations rt's MPD names for as, so that an
// AdaptationSet is converted only once each of them has a stored init.
// While rt ingests and its watcher has not read an MPD yet, they are
// unknown; the watcher wakes the registry once it has (attachSource). A VOD
// without an MPD lists none: its stored representations are all there is.
func (rt *channelRuntime) listedReps(as dashdecrypt.ASKey) ([]string, bool) {
	p := rt.ParsedMPD()
	if p == nil {
		return nil, rt.Mode() == ModeVOD
	}
	var ids []string
	for _, period := range p.Periods {
		if period.ID != as.PeriodID {
			continue
		}
		for _, a := range period.AdaptationSets {
			if a.ID != as.ASID {
				continue
			}
			for _, rep := range a.Representations {
				ids = append(ids, rep.ID)
			}
		}
	}
	return ids, true
}

// afterConversion rewrites what a VOD channel saved from its manifest, now
// that an AdaptationSet it describes is clear. What is served follows on its
// own: ParsedMPD strips the ContentProtection by the registry's generation.
func (m *Manager) afterConversion(rt *channelRuntime) {
	if rt.Mode() != ModeVOD || rt.ParsedMPD() == nil {
		// A VOD transition still to come saves the manifest.
		return
	}
	m.publishVOD(context.Background(), rt, publishConverted)
}

// urlVersion is what presentation.Channel.URLVersion is for rt: nil unless
// rt decrypts.
func (rt *channelRuntime) urlVersion() func(periodID, asID, repID string) uint64 {
	if rt.decrypt == nil {
		return nil
	}
	return rt.decrypt.URLVersion
}
