package pipeline

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/queue"
)

// protectedPipeline is a pool and a Processor with protection pr, running
// until cancel; done is closed when Run returns.
type protectedPipeline struct {
	ci     *index.ChannelIndex
	broker *queue.Broker
	cancel func()
	done   chan struct{}
}

func startProtectedPipeline(t *testing.T, pr Protection) protectedPipeline {
	t.Helper()
	cfg := config.Config{Store: config.StoreConfig{DataDir: t.TempDir(), KeepAllSegments: true}, Worker: config.WorkerConfig{FetchWorkers: 1, MaxRetriesStatic: 1}}
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	broker := queue.NewBroker(100)
	pool := fetch.NewPool(fetch.NewFetcher(nil, nil, 1<<20, time.Second), broker, cfg.Worker.FetchWorkers)
	p := NewProcessor(cfg, "ch", ci, broker)
	p.SetProtection(pr)
	ctx, cancel := context.WithCancel(t.Context())
	poolDone, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(poolDone); pool.Run(ctx) }()
	go func() { defer close(done); p.Run(ctx, pool) }()
	t.Cleanup(func() {
		cancel()
		<-poolDone
		<-done
	})
	return protectedPipeline{ci: ci, broker: broker, cancel: cancel, done: done}
}

func (pl protectedPipeline) push(t *testing.T, task *queue.SegmentTask) {
	t.Helper()
	if !pl.broker.PushPreserving(t.Context(), task) {
		t.Fatal("admission failed")
	}
}

// stuckKeys is a key server that answers nothing until release is closed,
// even once its request is cancelled. started is closed when the first
// request arrives, and returned is set when a request has returned.
type stuckKeys struct {
	started  chan struct{}
	release  chan struct{}
	returned atomic.Bool
}

func (k *stuckKeys) Get(ctx context.Context, _ string) ([]byte, error) {
	close(k.started)
	<-ctx.Done()
	<-k.release
	k.returned.Store(true)
	return nil, ctx.Err()
}

// Run does not return while a key its passthrough protection is warming is
// still being fetched, even one that outlives the cancellation, so a caller
// that waits for Run knows nothing is still writing to the key cache.
func TestRunWaitsForKeyWarming(t *testing.T) {
	// Ciphertext: four TS packets, a whole number of AES blocks.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte{0xAB}, 4*188))
	}))
	t.Cleanup(origin.Close)
	keys := &stuckKeys{started: make(chan struct{}), release: make(chan struct{})}
	pl := startProtectedPipeline(t, HLSPassthrough(keys))
	task := encryptedTask(1, "https://keys/k1")
	task.URL = origin.URL + "/media/1"
	pl.push(t, task)
	select {
	case <-keys.started:
	case <-time.After(5 * time.Second):
		t.Fatal("key warming did not start")
	}

	pl.cancel()
	select {
	case <-pl.done:
		t.Fatal("Run returned while a key fetch was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(keys.release)
	select {
	case <-pl.done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return once the key fetch did")
	}
	if !keys.returned.Load() {
		t.Error("Run returned before the key fetch")
	}
}

// keyedInits refuses every init until keys are added, as a DASH decrypt
// channel refuses an init whose key it does not hold.
type keyedInits struct {
	clearProtection
	epoch atomic.Uint64
	// abandoned holds the segment number Abandoned was last told of.
	abandoned atomic.Uint64
	stored    atomic.Uint64
}

func (p *keyedInits) Abandoned(task *queue.SegmentTask, _ error) { p.abandoned.Store(task.SegNo) }

// Stored records the segment Stored was last told of, and where the index
// still holds the representation from, as segment*1000 + from.
func (p *keyedInits) Stored(task *queue.SegmentTask, from func() uint64) {
	p.stored.Store(task.SegNo*1000 + from())
}

func (p *keyedInits) StoreInit(_ context.Context, _ *queue.SegmentTask, orig []byte, _ func() bool, _ dashdecrypt.FetchInit, write func([]byte) error) error {
	if p.epoch.Load() == 0 {
		return errors.New("no key for the init")
	}
	return write(orig)
}

func (p *keyedInits) KeyEpoch() uint64 { return p.epoch.Load() }

// An init refused for want of a key is prepared again for later media once
// the protection reports keys were added, even media without a live deadline.
// The protection is told of the media the refusal dropped, and of the
// media stored.
func TestRunRetriesAnInitOnceKeysAreAdded(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/init" {
			_, _ = w.Write(fmp4Init(90000))
			return
		}
		_, _ = w.Write(fmp4Segment(180000))
	}))
	t.Cleanup(origin.Close)
	pr := &keyedInits{}
	pl := startProtectedPipeline(t, pr)

	pl.push(t, initTask(1, origin.URL))
	awaitInitCondition(t, "media waiting on a refused init was not settled", pl.broker.Idle)
	if rep := pl.ci.FindRep("0", "0", "v0"); rep != nil && len(rep.Published()) != 0 {
		t.Fatal("media was stored without its init")
	}
	if got := pr.abandoned.Load(); got != 1 {
		t.Errorf("protection told of abandoned segment %d, want 1", got)
	}

	pr.epoch.Add(1)
	pl.push(t, initTask(2, origin.URL))
	awaitInitCondition(t, "media did not settle after keys were added", pl.broker.Idle)
	rep := pl.ci.FindRep("0", "0", "v0")
	if rep == nil || len(rep.Published()) != 1 || rep.Published()[0].SegNo != 2 {
		t.Fatal("the init was not prepared again once keys were added")
	}
	if got := pr.stored.Load(); got != 2000 {
		t.Errorf("protection told of stored segment %d from %d, want 2 from 0: nothing was let go of", got/1000, got%1000)
	}
}
