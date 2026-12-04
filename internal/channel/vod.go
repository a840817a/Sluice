package channel

// A channel's VOD: the index and MPD it serves once its ingest is complete,
// and what an operator is told about how it got there.

import (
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
	// vodWarnings lists the restart-safety steps that failed, by group
	// (vodWarningGroup), and is nil until one is recorded. They do not block
	// completion, which is served from the in-memory index regardless; they
	// tell an operator what a restart may lose. warnMu orders its writers.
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

// recordVODWarnings logs a VOD transition attempt's warnings of group g and
// publishes them in the channel status.
func recordVODWarnings(rt *channelRuntime, g vodWarningGroup, warnings []string) {
	for _, w := range warnings {
		slog.Warn("VOD transition step failed", "channel", rt.ID, "warning", w)
	}
	rt.vod.recordWarnings(g, warnings)
}
