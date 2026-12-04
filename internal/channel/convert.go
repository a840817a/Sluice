package channel

// Converting the AdaptationSets a DASH decrypt channel stored as ciphertext
// once it holds their keys: keys added later, or found at start.

import (
	"context"
	"log/slog"

	"github.com/a840817a/sluice/internal/dashdecrypt"
)

// launchConversions starts rt's converter, and the writer of its withheld
// segments (dashdecrypt.Registry.RunFlusher), if rt decrypts. Like every
// goroutine of the runtime it is counted in rt.wg, so m.mu must be held with
// rt published. A VOD channel's saved manifest is rewritten after each
// AdaptationSet it converts.
func (m *Manager) launchConversions(ctx context.Context, rt *channelRuntime) {
	if rt.decrypt == nil {
		return
	}
	rt.wg.Add(2)
	go func() {
		defer rt.wg.Done()
		rt.decrypt.RunFlusher(ctx)
	}()
	go func() {
		defer rt.wg.Done()
		rt.decrypt.RunConverter(ctx, rt.listedReps, rt.media.exclusive, func(_ dashdecrypt.ASKey, err error) {
			if err == nil {
				m.afterConversion(rt)
			}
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
	release, _ := rt.media.hold(context.Background())
	defer release()
	if rt.Mode() != ModeVOD || rt.ParsedMPD() == nil {
		// A VOD transition still to come saves the manifest.
		return
	}
	rt.configMu.Lock()
	a, err := m.vod.capture(rt, rt.VODIndex())
	rt.configMu.Unlock()
	if err != nil {
		slog.Warn("VOD manifest not rewritten after conversion", "channel", rt.ID, "err", err)
		return
	}
	manifests := append(a.periodWarnings, a.persistDASHManifests()...)
	for _, w := range manifests {
		slog.Warn("VOD manifest rewrite after conversion: "+w, "channel", rt.ID)
	}
	rt.vod.recordWarnings(manifestWarnings, manifests)
	a.writeOptional()
}

// urlVersion is what presentation.Channel.URLVersion is for rt: nil unless
// rt decrypts.
func (rt *channelRuntime) urlVersion() func(periodID, asID, repID string) uint64 {
	if rt.decrypt == nil {
		return nil
	}
	return rt.decrypt.URLVersion
}
