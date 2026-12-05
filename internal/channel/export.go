package channel

// The channel side of Export: locks, conflict guards and the hold that
// keeps a channel still while an internal/export job runs.

import (
	"context"

	"github.com/a840817a/sluice/internal/export"
)

// exportView describes rt (nil: a channel that is not running) to Inspect.
func (m *Manager) exportView(rt *channelRuntime) export.View {
	v := export.View{Free: m.exports.Free}
	if rt == nil {
		return v
	}
	sv := rt.Serving()
	v.Running = true
	// The VOD index and no other: the live one holds a window of the media.
	v.Index = rt.VODIndex()
	v.VOD = sv.Mode == ModeVOD && v.Index != nil
	v.DocOrder = sv.PeriodDocOrder()
	v.IsHLS = rt.IsHLSSource()
	v.DecryptMode = !v.IsHLS && sv.Config.DecryptOnIngest()
	if rt.decrypt != nil {
		v.Keys = rt.decrypt.Key
	}
	if rt.keys != nil {
		// Only what the gateway already holds (keys.json, or fetched while
		// it ingested): an Export never asks the key server.
		v.HLSKey = rt.keys.Cached
	}
	v.DefaultAudio = func(videoRep string) []string {
		var out []string
		for _, vr := range sv.Tracks.Variants {
			if vr.RepID != videoRep || vr.AudioGroup == "" {
				continue
			}
			for _, r := range sv.Tracks.Renditions {
				if r.GroupID == vr.AudioGroup && r.Default {
					out = append(out, r.RepID)
				}
			}
			for _, r := range sv.Tracks.Renditions {
				if r.GroupID == vr.AudioGroup && !r.Default {
					out = append(out, r.RepID)
				}
			}
		}
		return out
	}
	return v
}

// PreflightExport says whether sel could be exported from channel id now.
// It changes nothing and takes no lock, so it is advisory; StartExport and
// the job check again.
func (m *Manager) PreflightExport(id string, sel export.Selection) (export.Preflight, error) {
	if !m.hasChannel(id) {
		return export.Preflight{}, ErrChannelNotFound
	}
	return export.Inspect(m.exportView(m.running(id)), sel), nil
}

// StartExport queues an Export of channel id. The check and the queueing
// happen under the channel's operation lock, so a restore to live or a
// restart cannot slip in between them.
func (m *Manager) StartExport(id string, sel export.Selection) (export.Job, error) {
	op, err := m.admit(id, opExport)
	if err != nil {
		return export.Job{}, err
	}
	defer op.end()
	if !m.hasChannel(id) {
		return export.Job{}, ErrChannelNotFound
	}
	return m.exports.Start(id, m.exportView(m.running(id)), sel)
}

// ExportCatalogue is what the admin API may do with Exports once they
// exist: list, read, cancel, delete and download them. Starting one goes
// through StartExport; recovering and shutting down are the Manager's.
type ExportCatalogue interface {
	List(channelID string) []export.Job
	Get(id string) (export.Job, bool)
	Cancel(id string) error
	Delete(id string) error
	File(id string) (string, export.Job, error)
}

var _ ExportCatalogue = (*export.Runner)(nil)

// Exports is the catalogue of every channel's Exports. Exports outlive their
// channel, so a deleted channel's are listed and downloadable through it.
// Starting one goes through StartExport, which holds the channel's lock.
func (m *Manager) Exports() ExportCatalogue { return m.exports }

// recoverExports cleans up the Exports a crash or a stop left behind. It runs
// before any channel starts. Recover files every Export under its channel
// ID; those of a channel deleted before this start must not become the
// latest of a new one.
func (m *Manager) recoverExports() error { return m.exports.Recover(m.hasChannel) }

// latestExport is the channel's newest Export in any state, read from memory.
func (m *Manager) latestExport(id string) *export.Job {
	if j, ok := m.exports.Latest(id); ok {
		return &j
	}
	return nil
}

// holdForExport is the export.Hold of the Manager: it runs one Export job
// with the channel's media held. It mirrors TransitionToVOD: it is counted
// in rt.wg and its context is a child of the runtime's lifecycle context,
// so Stop cancels it and then joins it. That matters because the job can
// wait for the media lock behind a conversion, and Stop waits for both.
// A channel that is not running has nothing to hold; run's Inspect refuses
// it.
//
// It never takes the operation lock: StartExport and the operations it
// conflicts with hold that lock for short checks, while this runs for hours.
func (m *Manager) holdForExport(ctx context.Context, job export.Job, run func(context.Context, export.View) error) error {
	m.mu.RLock()
	rt := m.runtimes[job.ChannelID]
	if rt != nil {
		rt.wg.Add(1)
	}
	m.mu.RUnlock()
	if rt == nil {
		return run(ctx, m.exportView(nil))
	}
	defer rt.wg.Done()

	jobCtx, cancel := context.WithCancel(lifecycleContext(rt))
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()

	release, err := rt.media.hold(jobCtx)
	if err != nil {
		return err
	}
	defer release()
	return run(jobCtx, m.exportView(rt))
}
