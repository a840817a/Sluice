package channel

import (
	"context"
	"log/slog"

	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/progress"
)

// vodTransition is one attempt at the VOD transition, from a successful claim
// to its end. The caller claims first, through the channel's mode machine, so
// that an automatic completion and an operator's request have one winner; the
// attempt then owns every step after that, in order:
//
//  1. Bring ingest to rest through ingestControl: stop admission, drain what
//     was already admitted, join the pool and processor. The disk rebuild must
//     see every task accepted before the transition was requested.
//  2. Publish, as publishVOD's first publication: checkpoint media, rebuild
//     the full-history index from disk, checkpoint the source (for HLS, its
//     state and keys), capture and persist artifacts, commit the VOD config,
//     and enter VOD.
//  3. Write optional artifacts and call the completion observer.
//
// Cancellation is observed only in step 1. If ctx ends there the attempt is
// abandoned and nothing is published. Once publication has begun it completes,
// so Stop joins a VOD being committed rather than leaving half of one behind.
// The key checkpoint is the one exception: it goes to the network and is
// bounded by ctx and keyCheckpointTimeout, and a failure is only a warning.
//
// Per ADR-0004 a failed required artifact is a warning, not a failure: the
// warnings of one attempt accumulate and are recorded by group
// (vodWarningGroup), replacing those of any earlier attempt. Only a failed
// rebuild or capture, or a retry of a restored DASH VOD that cannot read its
// saved origin MPD (ADR-0012), fails the attempt, which leaves the channel
// in VOD failed for an operator to retry. A retry is a new attempt.
type vodTransition struct {
	m  *Manager
	rt *channelRuntime
}

func newVODTransition(m *Manager, rt *channelRuntime) *vodTransition {
	return &vodTransition{m: m, rt: rt}
}

// vodOutcome is how an attempt ended.
type vodOutcome int

const (
	// vodAbandoned: ctx ended before publication; nothing was written and the
	// mode is left as claimed, because the runtime is being stopped.
	vodAbandoned vodOutcome = iota
	// vodFailed: the rebuild or the capture failed, or a restored DASH VOD's
	// retry could not read its saved origin MPD. After the first
	// publication the channel is VOD failed; after a refetched or converted
	// one the VOD served before stays in place.
	vodFailed
	// vodCompleted: the channel is VOD.
	vodCompleted
)

// Run performs the attempt. ctx is the runtime's lifecycle context.
func (t *vodTransition) Run(ctx context.Context) vodOutcome {
	finalMPD, ok := t.quiesce(ctx)
	if !ok {
		return vodAbandoned
	}
	return t.publish(finalMPD)
}

// quiesce brings ingest to rest. It reports false if ctx ended first.
func (t *vodTransition) quiesce(ctx context.Context) (*imdp.ParsedMPD, bool) {
	in := t.rt.ingest
	finalMPD, ok := in.StopAdmission(ctx)
	if !ok || !in.AwaitDrain(ctx) {
		return nil, false
	}
	logStaticIngestShortfall(t.rt)
	if !in.Join(ctx) {
		return nil, false
	}
	return finalMPD, true
}

// publish publishes the VOD from disk (publishVOD), once ingest is at rest.
// It does not observe cancellation; see vodTransition.
func (t *vodTransition) publish(finalMPD *imdp.ParsedMPD) vodOutcome {
	if finalMPD != nil && finalMPD.MediaPresentationDuration > 0 {
		t.rt.vod.setDuration(finalMPD.MediaPresentationDuration)
	}
	outcome, _ := t.m.publishVOD(context.Background(), t.rt, publishFirst)
	return outcome
}

// staticIngestShortfall reports whether a finished static ingest holds fewer
// segments than the source named, and the two counts behind that judgement.
//
// A total the source never stated (a live stream) or one the enumeration capped
// cannot be compared against, so neither counts as short.
func staticIngestShortfall(snap progress.Snapshot, dropped uint64) (short bool, stored, expected uint64) {
	stored, expected = snap.SegmentsStored, snap.ExpectedSegments
	if !snap.TotalKnown || snap.TotalCapped || expected == 0 {
		return false, stored, expected
	}
	return stored < expected || dropped > 0, stored, expected
}

func logStaticIngestShortfall(rt *channelRuntime) {
	if rt.Broker == nil {
		return
	}
	if short, stored, expected := staticIngestShortfall(rt.Progress.Snapshot(), rt.Broker.Dropped()); short {
		// An idle broker means no work is left, not that the work was done: a
		// task shed under load leaves the queue just as empty as a task fetched.
		// The VOD is built from what reached disk, so say plainly that it is
		// incomplete rather than let a partial asset pass for a finished one.
		slog.Error("static ingest finished short of the source's segment count",
			"channel", rt.ID,
			"stored", stored,
			"expected", expected,
			"dropped", rt.Broker.Dropped(),
		)
	}
}
