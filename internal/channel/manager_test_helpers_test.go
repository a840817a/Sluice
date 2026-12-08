package channel

import (
	"context"
	"path/filepath"
	"testing"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashingest"
	"github.com/a840817a/sluice/internal/hlsingest"
	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/progress"
	"github.com/a840817a/sluice/internal/queue"
)

// newTestManager returns a Manager over an empty store of its own, kept out of
// the gateway's data directory.
func newTestManager(t *testing.T, gwCfg gocfg.Config) *Manager {
	t.Helper()
	st, err := NewStore(filepath.Join(t.TempDir(), "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	return NewManager(gwCfg, st)
}

// startForTest starts a channel the way the gateway's entry points do: its
// configuration is in the store first. A channel already stored keeps its
// stored configuration there, so a test that seeded the store controls what
// a restart reads back. Like start it is idempotent.
func (m *Manager) startForTest(ctx context.Context, id string, cfg Config) (*channelRuntime, error) {
	op, err := m.admit(id, opStart)
	if err != nil {
		return nil, err
	}
	defer op.end()
	if _, ok := m.store.Get(id); !ok {
		if err := m.store.Put(id, cfg); err != nil {
			return nil, err
		}
	}
	return m.start(ctx, id, cfg)
}

// runtimeOption replaces one piece of what completeRuntime builds.
type runtimeOption func(*ingestPipeline)

func withIndex(ci *index.ChannelIndex) runtimeOption {
	return func(p *ingestPipeline) { p.index = ci }
}
func withSource(s Source) runtimeOption { return func(p *ingestPipeline) { p.source = s } }
func withProgress(c *progress.Counters) runtimeOption {
	return func(p *ingestPipeline) { p.progress = c }
}
func withBroker(b *queue.Broker) runtimeOption {
	return func(p *ingestPipeline) { p.broker = b }
}
func withWatcher(w *dashingest.Watcher) runtimeOption {
	return func(p *ingestPipeline) { p.watcher = w }
}

// withHLS makes the runtime an HLS one: an HLS watcher and, when keys is not
// nil, a key cache.
func withHLS(w *hlsingest.Watcher, keys *hlskey.Cache) runtimeOption {
	return func(p *ingestPipeline) { p.hls, p.keys = w, keys }
}

// completeRuntime builds a runtime with everything Manager.start gives a
// production one: an index, progress counters, a broker, a source, a
// lifecycle context cancelled at test cleanup, its cancel function and an
// ingest control. It is not registered with a manager. A test overrides only
// the piece it is about, with an option; a test that needs the real
// construction path uses startForTest. Tests never build an ingestPipeline by
// hand.
func completeRuntime(t *testing.T, id string, cfg Config, opts ...runtimeOption) *channelRuntime {
	t.Helper()
	pl := &ingestPipeline{
		index:      index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}),
		fetchStore: fetchStore{broker: queue.NewBroker(16)},
		progress:   progress.New(),
		source:     &fakeSource{},
	}
	for _, o := range opts {
		o(pl)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rt := newRuntime(id, cfg, pl)
	rt.cancel = cancel
	rt.lifecycleCtx = ctx
	rt.ingest = &fakeIngest{}
	return rt
}

// runningStatuses returns the status of every running channel.
func runningStatuses(m *Manager) map[string]ChannelStatus {
	out := map[string]ChannelStatus{}
	for id, c := range m.Channels() {
		if c.Status.Running {
			out[id] = c.Status
		}
	}
	return out
}

// runningStatus returns a channel's status, and false unless it is running.
func runningStatus(m *Manager, id string) (ChannelStatus, bool) {
	c, ok := m.Channel(id)
	return c.Status, ok && c.Status.Running
}

// holdMedia takes rt's media gate as a conversion mid-swap would, and
// returns what releases it.
func holdMedia(t *testing.T, rt *channelRuntime) (release func()) {
	t.Helper()
	release, err := rt.media.hold(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return release
}
