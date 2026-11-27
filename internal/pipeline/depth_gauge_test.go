package pipeline

import (
	"context"
	"testing"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/metrics"
	"github.com/a840817a/sluice/internal/queue"
)

// The queue-depth gauge is per channel. A channel whose processor has stopped
// must not leave its series behind, or every channel ever run is exported
// forever.
func TestProcessorRunRemovesItsDepthGauge(t *testing.T) {
	const id = "depth-gauge-channel"
	broker := queue.NewBroker(4)
	pool := fetch.NewPool(fetch.NewFetcher(nil, fetch.NewOrigin(nil, "", ""), 0, 0), broker, 1)
	p := NewProcessor(config.Config{}, id, index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}), broker)
	metrics.BrokerDepth.WithLabelValues(id).Set(5)

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); p.Run(ctx, pool) }()
	cancel()
	<-stopped

	if metrics.BrokerDepth.DeleteLabelValues(id) {
		t.Error("the depth gauge series was still there after Run returned")
	}
}
