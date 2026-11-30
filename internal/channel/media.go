package channel

import (
	"context"
	"errors"

	"github.com/a840817a/sluice/internal/pipeline"
)

// mediaGate is the one way to get exclusive use of a channel's stored media.
// Whoever holds it is the only writer: the VOD transition from its rebuild to
// its local artifacts, the final phase of a conversion, a VOD fetching the
// segments it withheld (refetchIntoVOD), and an export reading a directory a
// conversion could swap.
//
// Lock order: media, then configMu, then Manager.mu (read), then store.mu.
// A goroutine that holds configMu never takes media.
type mediaGate struct {
	sem chan struct{}
	// processor stores the channel's media while it ingests; nil for a channel
	// started in VOD, which ingests nothing. Its goroutine is the exclusive
	// writer then, so exclusive runs fn there instead of taking the gate.
	processor *pipeline.Processor
}

func newMediaGate(p *pipeline.Processor) *mediaGate {
	return &mediaGate{sem: make(chan struct{}, 1), processor: p}
}

// hold takes the gate, giving up when ctx ends, and returns what releases it.
// Whoever holds the gate (a conversion, or another VOD step) may run for a
// long time, which is why waiting for it must be cancellable.
func (g *mediaGate) hold(ctx context.Context) (release func(), err error) {
	select {
	case g.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-g.sem
		return nil, err
	}
	return func() { <-g.sem }, nil
}

// exclusive runs fn while nothing else writes the stored media: on the
// processor's goroutine while it ingests, and otherwise holding the gate,
// which keeps it apart from the VOD transition. The processor stops for good
// when the VOD transition joins it, and a runtime started in VOD never runs
// one.
func (g *mediaGate) exclusive(ctx context.Context, fn func() error) error {
	if g.processor != nil {
		err := g.processor.Exclusive(ctx, fn)
		if !errors.Is(err, pipeline.ErrStopped) || ctx.Err() != nil {
			return err
		}
	}
	release, err := g.hold(ctx)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}
