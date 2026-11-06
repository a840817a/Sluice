package channel

// The channel side of Export: locks, conflict guards and the executor that
// runs an internal/export job under the channel's media lock.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/export"
)

// ErrExportActive: an Export is queued or running for the channel, so it
// cannot be restarted, restored to live, or edited in a way that restarts it.
var ErrExportActive = errors.New("an export is queued or running for this channel")

// ExportRejected is returned by StartExport when the selection cannot be
// exported. Preflight holds the reasons.
type ExportRejected struct{ Preflight export.Preflight }

func (e *ExportRejected) Error() string {
	return "export refused: " + export.FormatReasons(e.Preflight.Reasons)
}

// DiskOnly reports whether the only reason is the lack of disk space.
func (e *ExportRejected) DiskOnly() bool {
	rs := e.Preflight.Reasons
	return len(rs) > 0 && !hasOtherThan(rs, export.CodeDiskInsufficient)
}

func hasOtherThan(rs []export.Reason, code string) bool {
	for _, r := range rs {
		if r.Code != code {
			return true
		}
	}
	return false
}

// exportView describes rt (nil: a channel that is not running) to Inspect.
func (m *Manager) exportView(rt *Runtime) export.View {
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
	v.DecryptMode = !v.IsHLS && sv.Config.canonicalKeyMode() == KeyModeDecrypt
	held := cenc.KeySet{}
	for _, s := range sv.Config.ContentKeys {
		if k, err := cenc.ParseKey(s); err == nil {
			held[k.KID] = k.Value
		}
	}
	v.Keys = held.Lookup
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
	if !m.HasChannel(id) {
		return export.Preflight{}, ErrChannelNotFound
	}
	return export.Inspect(m.exportView(m.Get(id)), sel), nil
}

// StartExport queues an Export of channel id. The check and the queueing
// happen under the channel's operation lock, so a restore to live or a
// restart cannot slip in between them.
func (m *Manager) StartExport(id string, sel export.Selection) (export.Job, error) {
	defer m.lockOperation(id)()
	if !m.HasChannel(id) {
		return export.Job{}, ErrChannelNotFound
	}
	p := export.Inspect(m.exportView(m.Get(id)), sel)
	if !p.Eligible {
		return export.Job{}, &ExportRejected{Preflight: p}
	}
	return m.exports.Enqueue(id, p.Selection, p.EstimatedBytes)
}

// ListExports lists the Exports of channelID, or of every channel when empty.
// Exports outlive their channel, so a deleted channel's are listed too.
func (m *Manager) ListExports(channelID string) []export.Job { return m.exports.List(channelID) }

// GetExport returns one Export by its global ID.
func (m *Manager) GetExport(id string) (export.Job, bool) { return m.exports.Get(id) }

// CancelExport cancels a queued or running Export.
func (m *Manager) CancelExport(id string) error { return m.exports.Cancel(id) }

// DeleteExport deletes an ended Export and its file.
func (m *Manager) DeleteExport(id string) error { return m.exports.Delete(id) }

// ExportFile returns the path of a completed Export's file.
func (m *Manager) ExportFile(id string) (string, export.Job, error) { return m.exports.File(id) }

// RecoverExports cleans up the Exports a crash or a stop left behind. It runs
// before any channel starts.
func (m *Manager) RecoverExports() error {
	err := m.exports.Recover()
	// Recover files every Export under its channel ID; those of a channel
	// deleted before this start must not become the latest of a new one.
	return errors.Join(err, m.exports.DetachExcept(m.HasChannel))
}

// latestExport is the channel's newest Export in any state, read from memory.
func (m *Manager) latestExport(id string) *export.Job {
	if j, ok := m.exports.Latest(id); ok {
		return &j
	}
	return nil
}

// errIfExportActive is the guard of every operation that would restart or
// restore the channel. id's operation lock must be held.
func (m *Manager) errIfExportActive(id string) error {
	if m.exports.Busy(id) {
		return ErrExportActive
	}
	return nil
}

// runExport runs one Export job. It mirrors TransitionToVOD: it is counted
// in rt.wg and its context is a child of the runtime's lifecycle context,
// so Stop cancels it and then joins it. That matters because the job can
// wait for the media lock behind a conversion, and Stop waits for both.
//
// It never takes the operation lock: StartExport and the guards hold that
// lock for short checks, while this runs for hours.
func (m *Manager) runExport(ctx context.Context, w *export.Work) error {
	id := w.Job.ChannelID
	m.mu.RLock()
	rt := m.runtimes[id]
	if rt != nil {
		rt.wg.Add(1)
	}
	m.mu.RUnlock()
	if rt == nil {
		return &export.FailError{Failure: export.Failure{Code: export.CodeChannelNotRunning, Detail: "the channel is not running"}}
	}
	defer rt.wg.Done()

	jobCtx, cancel := context.WithCancel(lifecycleContext(rt))
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()

	if err := lockMedia(jobCtx, &rt.mediaMu); err != nil {
		return err
	}
	defer rt.mediaMu.Unlock()

	// With the media held still: the mode may have changed while the job
	// waited, and the stored media may have changed under a conversion.
	p := export.Inspect(m.exportView(rt), w.Job.Selection)
	if !p.Eligible {
		first := p.Reasons[0]
		return &export.FailError{Failure: export.Failure{Code: first.Code, Detail: first.Detail, Reasons: p.Reasons}}
	}
	return w.Write(jobCtx, p)
}

// lockMedia takes mu, giving up when ctx ends. sync.Mutex has no cancellable
// Lock, and whoever holds it (a conversion, or another VOD step) may run for
// a long time.
func lockMedia(ctx context.Context, mu *sync.Mutex) error {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for !mu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	if err := ctx.Err(); err != nil {
		mu.Unlock()
		return err
	}
	return nil
}
