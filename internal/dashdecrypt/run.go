package dashdecrypt

// The registry's background work: the converter, the goroutine that
// converts a channel's stored ciphertext AdaptationSets once the registry
// holds their keys, and the writer of the withheld records.

import (
	"context"
	"log/slog"
	"sync"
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
}

// Run runs the registry's background work until ctx ends: the converter
// and the writer of the withheld records. It returns once both returned.
//
// The converter converts, one at a time, every AdaptationSet the registry
// finds convertible: once at start, and again each time it may have become
// so, such as when keys are added or the channel reads its MPD
// (Reconsider). The writer writes what changed (runFlusher), and once more
// when ctx ends.
func (r *Registry) Run(ctx context.Context, h Hooks) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.runFlusher(ctx)
	}()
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
