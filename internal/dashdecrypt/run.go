package dashdecrypt

// The converter: the goroutine that converts a channel's stored ciphertext
// AdaptationSets once the registry holds their keys.

import (
	"context"
	"log/slog"
)

// RunConverter converts, one at a time, every AdaptationSet the registry
// finds convertible: once at start, and again each time it may have become
// so, such as when keys are added or the channel reads its MPD
// (Reconsider). It returns once ctx ends.
//
// Each attempt ctx does not interrupt is settled: settled is called with
// the AdaptationSet and nil once the converted one is swapped in and its
// staging removed, or with the failure once its warning is recorded. It is
// called outside every lock of the registry, after exclusive returned.
func (r *Registry) RunConverter(ctx context.Context, listed ListedReps, exclusive Exclusive, settled func(as ASKey, err error)) {
	for {
		pending, err := r.convertible(listed)
		if err != nil {
			slog.Warn("listing AdaptationSets to convert failed", "channel", r.channelID, "err", err)
		}
		for _, c := range pending {
			if ctx.Err() != nil {
				return
			}
			err := r.convertAS(ctx, c, exclusive)
			if err != nil && ctx.Err() != nil {
				return
			}
			settled(c.AS, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		}
	}
}
