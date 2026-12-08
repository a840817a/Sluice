package channel

// A channel's VOD: the index and MPD it serves once its ingest is complete,
// and what an operator is told about how it got there; and the one sequence
// that publishes it from disk.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a840817a/sluice/internal/dashingest"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// channelVOD is the VOD state of one runtime, and nothing outside this file
// writes it. Its fields are written by the VOD transition, the refetch and
// the restore while HTTP handlers read them, so they are atomics.
type channelVOD struct {
	vodOnce sync.Once
	vodDone chan struct{} // closed when the VOD index is ready
	// restoredDesc is the DASH description a runtime restored in VOD read
	// back from disk; its watcher never runs (channelRuntime.description).
	restoredDesc atomic.Pointer[dashingest.Description]
	// vodWarnings lists what an operator should know about the VOD, by group
	// (vodWarningGroup): the restart-safety steps that failed, and where a
	// hole ends playback short of what is stored. It is nil until one is
	// recorded. None blocks completion, which is served from the in-memory
	// index regardless. warnMu orders its writers.
	warnMu        sync.Mutex
	vodWarnings   atomic.Pointer[[vodWarningGroups][]string]
	vodIndex      atomic.Pointer[index.ChannelIndex] // non-nil after a successful VOD transition
	vodMPD        atomic.Pointer[imdp.ParsedMPD]     // DASH: what ParsedMPD returns once VOD (Description.VOD)
	finalDuration atomic.Int64                       // time.Duration: mediaPresentationDuration from finalMPD
}

func newChannelVOD() *channelVOD {
	return &channelVOD{vodDone: make(chan struct{})}
}

// done is closed once the channel serves its VOD index.
func (v *channelVOD) done() <-chan struct{} { return v.vodDone }

// servedIndex is the VOD index, or nil before the channel has one.
func (v *channelVOD) servedIndex() *index.ChannelIndex { return v.vodIndex.Load() }

// setIndex makes ci the VOD index the channel serves.
func (v *channelVOD) setIndex(ci *index.ChannelIndex) { v.vodIndex.Store(ci) }

// mpd is the DASH MPD the VOD serves, or nil before the channel has one.
func (v *channelVOD) mpd() *imdp.ParsedMPD { return v.vodMPD.Load() }

func (v *channelVOD) setMPD(p *imdp.ParsedMPD) { v.vodMPD.Store(p) }

// restoredDescription is the DASH description read back from disk, or nil.
func (v *channelVOD) restoredDescription() *dashingest.Description { return v.restoredDesc.Load() }

func (v *channelVOD) setRestoredDescription(d *dashingest.Description) { v.restoredDesc.Store(d) }

// vodWarningGroup is one of the groups of VOD warnings (ADR-0004). Each is
// recorded whole, replacing what the group held before, and status lists
// them in this order.
type vodWarningGroup int

const (
	// transitionWarnings are about the VOD transition's own steps: the media
	// and source checkpoints, the VOD state persisted, and a restore that
	// could not read the origin MPD. The first publication and a restore
	// record them.
	transitionWarnings vodWarningGroup = iota
	// manifestWarnings are about the DASH manifests saved: the periods they
	// leave out and the files not written. Every publication records them,
	// so a republish that saved the files clears a failure an earlier one
	// reported.
	manifestWarnings
	// playbackWarnings are about what the VOD serves of what it stores:
	// where a hole in the stored audio or video ends playback short of the
	// rest. Every publication, and a restore, records them, so filling the
	// hole clears the line.
	playbackWarnings
	vodWarningGroups
)

// recordWarnings replaces group g of the VOD warnings with ws.
func (v *channelVOD) recordWarnings(g vodWarningGroup, ws []string) {
	v.warnMu.Lock()
	defer v.warnMu.Unlock()
	var next [vodWarningGroups][]string
	if cur := v.vodWarnings.Load(); cur != nil {
		next = *cur
	}
	next[g] = ws
	v.vodWarnings.Store(&next)
}

// warnings is what status reports as vod_warnings: every group, in order.
func (v *channelVOD) warnings() []string {
	w := v.vodWarnings.Load()
	if w == nil {
		return nil
	}
	return slices.Concat(w[:]...)
}

func (v *channelVOD) duration() time.Duration { return time.Duration(v.finalDuration.Load()) }

func (v *channelVOD) setDuration(d time.Duration) { v.finalDuration.Store(int64(d)) }

// enterVOD makes vodCI the index the channel serves and marks its ingest
// complete. It runs at most once per runtime, whether the channel got there
// through a transition or restarted in VOD; transitioned says which, because
// only a transition changes the mode. The index is stored before the mode
// changes, so a reader never sees VOD without the index that goes with it.
func (rt *channelRuntime) enterVOD(vodCI *index.ChannelIndex, transitioned bool) {
	v := rt.vod
	v.vodOnce.Do(func() {
		v.vodIndex.Store(vodCI)
		if transitioned {
			// Only the transition that claimed the channel moves it out of
			// transitioning, so a refusal here means that invariant broke.
			// The index is already stored and there is no earlier state to
			// return to, so it is reported rather than recovered from.
			if from, ok := rt.modes.Complete(); !ok {
				slog.Error("VOD transition completed but the channel was not transitioning",
					"channel", rt.ID, "mode", from)
			}
		}
		// The discovery total may never have been known — a restarted channel
		// does not keep it on disk — so the stored count stands in for it.
		snap := rt.Progress.Snapshot()
		if !snap.TotalKnown {
			rt.Progress.SetExpectedTotal(snap.SegmentsStored)
		}
		rt.Progress.MarkIngestComplete()
		close(v.vodDone)
	})
}

// recordPlaybackWarnings publishes in the channel status where the VOD it
// serves ends short of what it stores (presentation.Generator.VODCuts), and
// logs each line. An empty list clears what an earlier publication said.
func recordPlaybackWarnings(rt *channelRuntime, warnings []string) {
	for _, w := range warnings {
		slog.Warn("VOD playback ends before the stored media", "channel", rt.ID, "warning", w)
	}
	rt.vod.recordWarnings(playbackWarnings, warnings)
}

// recordVODWarnings logs a VOD transition attempt's warnings of group g and
// publishes them in the channel status.
func recordVODWarnings(rt *channelRuntime, g vodWarningGroup, warnings []string) {
	for _, w := range warnings {
		slog.Warn("VOD transition step failed", "channel", rt.ID, "warning", w)
	}
	rt.vod.recordWarnings(g, warnings)
}

// vodPublication is one of the ways a channel's VOD is published from disk.
// publishVOD runs the same sequence for each; the comments there mark the
// steps only some of them take.
type vodPublication int

const (
	// publishFirst is the VOD transition's: it checkpoints the media and the
	// source, commits the VOD configuration and moves the mode to VOD.
	publishFirst vodPublication = iota
	// publishRefetched publishes a VOD again once withheld segments were
	// fetched into it (fetchBack): it swaps in the index rebuilt with
	// them.
	publishRefetched
	// publishConverted saves a VOD's manifests again once a conversion made
	// an AdaptationSet clear (afterConversion). The segments it serves are
	// the same, so it keeps the index it serves rather than rebuild it.
	publishConverted
)

// publishVOD publishes rt's VOD from what is on disk, as kind says. It owns
// the order of the steps and the locks around them: the media gate, then
// configMu, then Manager.mu (read), then store.mu.
//
// It does not observe cancellation, so Stop joins a VOD being committed
// rather than leaving half of one behind. The one exception is the
// refetched kind's wait for the media gate, which ctx ends: then nothing
// happens and it reports vodAbandoned. The first publication's key
// checkpoint is bounded on its own (vodAsset.checkpointSource).
//
// The first publication reports its outcome as vodTransition does; a
// failed rebuild or capture, or a restored DASH VOD whose origin MPD cannot
// be read, leaves the channel VOD failed. A refetched or
// converted publication that fails leaves the VOD served before in place.
// whole reports that the VOD now serves what was published and its saved
// DASH manifests were all written, which is what lets the refetch drop the
// records of the segments it fetched.
func (m *Manager) publishVOD(ctx context.Context, rt *channelRuntime, kind vodPublication) (outcome vodOutcome, whole bool) {
	first := kind == publishFirst
	gate := context.Background()
	if kind == publishRefetched {
		gate = ctx
	}
	// A conversion of stored media waits until the artifacts are written, so
	// the rebuild and every artifact see each AdaptationSet whole.
	release, err := rt.media.hold(gate)
	if err != nil {
		return vodAbandoned, false
	}
	defer release()

	// The transition group, [first] only. Every exit below records it.
	var warnings []string
	if first {
		warnings = m.vod.checkpointMedia(rt)
		// A runtime restored VOD failed has no origin MPD: its retry reads
		// the one the first transition saved again, and fails as the
		// restore did while it is still missing (ADR-0012).
		if rt.restored {
			if err := m.vod.restoreOriginMPD(rt); err != nil {
				slog.Error("VOD retry failed", "channel", rt.ID, "err", err)
				recordVODWarnings(rt, transitionWarnings, append(warnings, "restore VOD: "+err.Error()))
				rt.modes.Fail()
				return vodFailed, false
			}
		}
	}

	vodCI := rt.VODIndex()
	if kind != publishConverted {
		vodCI, err = rebuildVODIndex(m.gwCfg.Store.DataDir, rt.ID, rt.Config())
		if err != nil {
			if !first {
				// The VOD index already served stays: it is what was stored
				// before.
				slog.Warn("VOD not rebuilt after fetching withheld segments", "channel", rt.ID, "err", err)
				return vodFailed, false
			}
			slog.Error("VOD rebuild failed", "channel", rt.ID, "err", err)
			// Ingest is already stopped. Expose a retryable failure rather
			// than claiming live ingest or leaving a completed attempt
			// "transitioning". The checkpoint's warnings may explain the
			// failure, so keep them.
			recordVODWarnings(rt, transitionWarnings, warnings)
			rt.modes.Fail()
			return vodFailed, false
		}
	}

	if first {
		// Before configMu: it may wait on a key server
		// (vodAsset.checkpointSource).
		warnings = append(warnings, m.vod.checkpointSource(rt, vodCI.Snapshot())...)
	}

	// A hot edit cannot change the configuration between manifest
	// generation, the store commit, and runtime publication. Stop never
	// acquires configMu.
	rt.configMu.Lock()
	a, err := m.vod.capture(rt, vodCI)
	if err != nil {
		rt.configMu.Unlock()
		switch kind {
		case publishFirst:
			slog.Error("VOD artifact capture failed", "channel", rt.ID, "err", err)
			recordVODWarnings(rt, transitionWarnings, warnings)
			rt.modes.Fail()
		case publishRefetched:
			slog.Warn("VOD not republished after fetching withheld segments", "channel", rt.ID, "err", err)
		case publishConverted:
			slog.Warn("VOD manifest not rewritten after conversion", "channel", rt.ID, "err", err)
		}
		return vodFailed, false
	}
	saveWarnings := a.persistDASHManifests()
	manifests := append(a.periodWarnings, saveWarnings...)
	var cb func(channelID string)
	if first {
		m.mu.RLock()
		cb = m.onVODReady
		m.mu.RUnlock()
		// Merge under the store's lock rather than Get+Put: an operator can
		// be saving an edit to this same channel right now, and a plain
		// read-modify-write would silently drop whichever side lost.
		merged, syncErr, saveErr := m.store.update(rt.ID, func(c *Config) { c.IsVOD = true })
		if saveErr != nil {
			warnings = append(warnings, fmt.Sprintf("persist VOD state: %v", saveErr))
		} else {
			// The rename happened, so the new config is committed even when
			// its directory sync failed.
			rt.setConfig(merged)
			if syncErr != nil {
				warnings = append(warnings, fmt.Sprintf("sync VOD state: %v", syncErr))
			}
		}
	}
	switch kind {
	case publishFirst:
		recordVODWarnings(rt, transitionWarnings, warnings)
		recordVODWarnings(rt, manifestWarnings, manifests)
		recordPlaybackWarnings(rt, a.playbackWarnings)
	case publishRefetched:
		for _, w := range manifests {
			slog.Warn("VOD republished after fetching withheld segments: "+w, "channel", rt.ID)
		}
		rt.vod.recordWarnings(manifestWarnings, manifests)
		recordPlaybackWarnings(rt, a.playbackWarnings)
	case publishConverted:
		for _, w := range manifests {
			slog.Warn("VOD republished after conversion: "+w, "channel", rt.ID)
		}
		rt.vod.recordWarnings(manifestWarnings, manifests)
		recordPlaybackWarnings(rt, a.playbackWarnings)
	}
	if a.originMPD != nil {
		rt.vod.setMPD(a.originMPD)
	}
	switch kind {
	case publishFirst:
		rt.enterVOD(vodCI, true)
	case publishRefetched:
		rt.vod.setIndex(vodCI)
		stored := storedSegments(vodCI)
		rt.Progress.SeedStored(stored)
		// enterVOD may have taken the stored count as the total, so the
		// segments fetched since must raise it. The largest value wins, so a
		// total the source declared is untouched unless it was below what is
		// stored.
		rt.Progress.SetExpectedTotal(stored)
	}
	rt.configMu.Unlock()

	if first {
		slog.Info("channel VOD ready", "id", rt.ID)
		// A runtime restored VOD failed had no MPD to list its
		// representations by, so its converter converted nothing; it lists
		// them now.
		if rt.restored && rt.decrypt != nil {
			rt.decrypt.Reconsider()
		}
	}

	// Optional artifacts use the same capture, but cannot revoke durable
	// VOD. They remain inside the counted goroutine that publishes, so Stop
	// also joins their writes.
	a.writeOptional()
	if cb != nil {
		rt.wg.Add(1)
		go func() { defer rt.wg.Done(); cb(rt.ID) }()
	}
	return vodCompleted, len(saveWarnings) == 0
}

// restoreVOD brings rt back up in VOD from what its transition persisted,
// without a new transition, and returns the mode the runtime starts in. It
// reads the origin MPD back, serves the index restored from disk as the VOD
// index, and puts every stored period back into that MPD
// (dashingest.Description.VOD), in that order: the periods are found in the
// VOD index. An HLS channel's description comes back with its watcher
// (hlsingest.NewWatcher).
//
// A DASH channel whose saved origin MPD cannot be read has nothing to
// describe its stored media from: it starts VOD failed, with the reason as
// its VOD warning, for an operator to retry (ADR-0012).
func (m *Manager) restoreVOD(rt *channelRuntime) ChannelMode {
	if err := m.vod.restoreOriginMPD(rt); err != nil {
		recordVODWarnings(rt, transitionWarnings, []string{"restore VOD: " + err.Error()})
		slog.Warn("channel restored VOD failed", "id", rt.ID, "err", err)
		return ModeVODFailed
	}
	rt.vod.recordWarnings(transitionWarnings, nil)
	// A restored VOD channel is complete by definition: nothing further will
	// be ingested, and what is on disk is the whole asset. Saying so lets the
	// card render "finished" rather than an empty progress bar.
	rt.enterVOD(rt.liveIndex, false)

	if rt.watcher != nil {
		if vod := rt.VODIndex(); vod != nil {
			merged, warnings := rt.description().VOD(vod.Snapshot())
			for _, w := range warnings {
				slog.Warn("VOD restore: "+w, "channel", rt.ID)
			}
			rt.vod.recordWarnings(manifestWarnings, warnings)
			rt.vod.setMPD(merged)
		}
	}
	if vod := rt.VODIndex(); vod != nil {
		sv := rt.servingAs(ModeVOD, vod)
		recordPlaybackWarnings(rt, m.vod.render.VODCuts(sv.Channel, vod.Snapshot()))
	}

	slog.Info("channel restored in VOD mode", "id", rt.ID)
	return ModeVOD
}
