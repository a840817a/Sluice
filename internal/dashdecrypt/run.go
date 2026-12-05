package dashdecrypt

// The registry's background work: the converter, the goroutine that
// converts a channel's stored ciphertext AdaptationSets once the registry
// holds their keys, the writer of the withheld records, and the refetch,
// which hands a VOD the withheld segments whose keys it holds.

import (
	"context"
	"log/slog"
	"sync"

	"github.com/a840817a/sluice/internal/queue"
)

// Hooks is what Run needs from the channel.
type Hooks struct {
	Listed    ListedReps
	Exclusive Exclusive
	// Settled is called for each conversion attempt the context does not
	// interrupt: with the AdaptationSet and nil once the converted one is
	// swapped in and its staging removed, or with the failure once its
	// warning is recorded. It is called outside every lock of the
	// registry, after Exclusive returned.
	Settled func(as ASKey, err error)
	// VODServed is closed once the channel serves its VOD. The refetch waits
	// for it; nil means the channel never fetches back (no refetch loop).
	VODServed <-chan struct{}
	// VODStarts returns what planRefetch judges against: for each period
	// the VOD publishes a segment of, the earliest start, in seconds.
	VODStarts func() map[string]float64
	// FetchBack fetches tasks into the VOD and publishes it again. It
	// returns those now stored and named by the VOD's saved manifests, or
	// nil when the republish was not whole. It is called with no registry
	// lock held and never after ctx ended.
	FetchBack func(ctx context.Context, tasks []*queue.SegmentTask) []*queue.SegmentTask
}

// Run runs the registry's background work until ctx ends: the converter,
// the writer of the withheld records and, when h.FetchBack is set, the
// refetch. It returns once all of them returned.
//
// The converter converts, one at a time, every AdaptationSet the registry
// finds convertible: once at start, and again each time it may have become
// so, such as when keys are added or the channel reads its MPD
// (Reconsider). The writer writes what changed (runFlusher), and once more
// when ctx ends. The refetch (runRefetch) hands the VOD what it is to fetch
// back once it is served, and again each time keys are added.
func (r *Registry) Run(ctx context.Context, h Hooks) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.runFlusher(ctx)
	}()
	if h.FetchBack != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.runRefetch(ctx, h)
		}()
	}
	for {
		pending, err := r.convertible(h.Listed)
		if err != nil {
			slog.Warn("listing AdaptationSets to convert failed", "channel", r.channelID, "err", err)
		}
		for _, c := range pending {
			if ctx.Err() != nil {
				return
			}
			err := r.convertAS(ctx, c, h.Exclusive)
			if err != nil && ctx.Err() != nil {
				return
			}
			h.Settled(c.AS, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		}
	}
}

// runRefetch waits until the channel serves its VOD, then plans what the
// VOD is to fetch back (planRefetch) and hands it to h.FetchBack: first as
// soon as the VOD is served, which covers keys added before or while the
// channel became VOD, then again on each wake-up AddKeys sends
// (refetchWake). Wake-ups that arrive during a run, or before the VOD is
// served, cost one more plan.
// What FetchBack returns as stored leaves the records (refetched), even if
// ctx ended while it ran: only a whole republish returns any.
func (r *Registry) runRefetch(ctx context.Context, h Hooks) {
	select {
	case <-h.VODServed:
	case <-ctx.Done():
		return
	}
	for {
		tasks := r.planRefetch(h.VODStarts())
		if len(tasks) > 0 && ctx.Err() == nil {
			if done := h.FetchBack(ctx, tasks); len(done) > 0 {
				r.refetched(done)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-r.refetchWake:
		}
	}
}

// wakeRefetch wakes the refetch (runRefetch), unless a wake-up is already
// pending: keys were added, which may unblock withheld segments.
func (r *Registry) wakeRefetch() {
	select {
	case r.refetchWake <- struct{}{}:
	default:
	}
}
