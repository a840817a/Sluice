package fetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/queue"
)

// heldPool is a pool of two workers over a broker holding n tasks, started on
// a context the test ends. calls counts the origin's requests.
func heldPool(t *testing.T, n int, hold func() bool) (pool *Pool, broker *queue.Broker, calls *atomic.Int32, stop func()) {
	t.Helper()
	calls = new(atomic.Int32)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte("media"))
	}))
	t.Cleanup(origin.Close)
	broker = queue.NewBroker(16)
	for i := 1; i <= n; i++ {
		broker.Push(&queue.SegmentTask{SegNo: uint64(i), URL: origin.URL, Format: queue.FormatTS})
	}
	pool = NewPool(NewFetcher(origin.Client(), nil, 0, time.Second), broker, 2)
	if hold != nil {
		pool.SetHold(hold)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { pool.Run(ctx); close(done) }()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("pool did not stop")
		}
	}
	t.Cleanup(cancel)
	return pool, broker, calls, stop
}

// While the hold reports true no worker takes a task and the origin sees no
// request; once it reports false the queued tasks are fetched.
func TestPoolTakesNothingWhileHeld(t *testing.T) {
	var held atomic.Bool
	held.Store(true)
	pool, broker, calls, stop := heldPool(t, 3, held.Load)
	defer stop()

	time.Sleep(350 * time.Millisecond)
	if calls.Load() != 0 || broker.Len() != 3 {
		t.Fatalf("held: %d requests, %d queued, want 0 and 3", calls.Load(), broker.Len())
	}
	select {
	case r := <-pool.Results():
		t.Fatalf("held pool produced a result: %+v", r)
	default:
	}

	held.Store(false)
	for i := 0; i < 3; i++ {
		select {
		case r := <-pool.Results():
			if r.Err != nil {
				t.Fatalf("fetch: %v", r.Err)
			}
			r.Attempt.Finish()
		case <-time.After(3 * time.Second):
			t.Fatalf("released pool fetched %d of 3 tasks", i)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("requests = %d, want 3", calls.Load())
	}
}

// A held pool still ends with its context.
func TestPoolStopsWhileHeld(t *testing.T) {
	_, _, _, stop := heldPool(t, 1, func() bool { return true })
	stop()
}

// A fetch under way when the hold engages finishes and its result is
// delivered; the next task waits.
func TestPoolHoldLetsAFetchInFlightFinish(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(arrived)
			<-release
		}
		_, _ = w.Write([]byte("media"))
	}))
	defer origin.Close()
	broker := queue.NewBroker(16)
	for i := 1; i <= 2; i++ {
		broker.Push(&queue.SegmentTask{SegNo: uint64(i), URL: origin.URL, Format: queue.FormatTS})
	}
	var held atomic.Bool
	pool := NewPool(NewFetcher(origin.Client(), nil, 0, 5*time.Second), broker, 1)
	pool.SetHold(held.Load)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pool.Run(ctx)

	<-arrived
	held.Store(true)
	close(release)
	select {
	case r := <-pool.Results():
		if r.Err != nil || r.Task.SegNo != 1 {
			t.Fatalf("result = %+v, want segment 1 fetched", r)
		}
		r.Attempt.Finish()
	case <-time.After(3 * time.Second):
		t.Fatal("the fetch in flight did not finish")
	}
	time.Sleep(350 * time.Millisecond)
	if requests.Load() != 1 || broker.Len() != 1 {
		t.Errorf("after the hold: %d requests, %d queued, want 1 and 1", requests.Load(), broker.Len())
	}
}

// With no hold set the pool fetches as it always did.
func TestPoolWithoutHoldFetches(t *testing.T) {
	pool, _, calls, stop := heldPool(t, 2, nil)
	defer stop()
	for i := 0; i < 2; i++ {
		select {
		case r := <-pool.Results():
			r.Attempt.Finish()
		case <-time.After(3 * time.Second):
			t.Fatalf("fetched %d of 2 tasks", i)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("requests = %d, want 2", calls.Load())
	}
}

// A held pool drops the queued tasks that expired, though no worker pops
// them, and keeps the rest.
func TestPoolPrunesExpiredTasksWhileHeld(t *testing.T) {
	broker := queue.NewBroker(16)
	soon := &queue.SegmentTask{SegNo: 1, Deadline: time.Now().Add(100 * time.Millisecond)}
	later := &queue.SegmentTask{SegNo: 2, Deadline: time.Now().Add(time.Hour)}
	forever := &queue.SegmentTask{SegNo: 3}
	for _, task := range []*queue.SegmentTask{soon, later, forever} {
		broker.Push(task)
	}
	pool := NewPool(NewFetcher(nil, nil, 0, time.Second), broker, 2)
	pool.SetHold(func() bool { return true })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go pool.Run(ctx)

	deadline := time.Now().Add(4 * time.Second)
	for broker.Dropped() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the held pool never dropped the expired task")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if broker.Dropped() != 1 || broker.Len() != 2 {
		t.Errorf("dropped %d, queued %d, want 1 and 2", broker.Dropped(), broker.Len())
	}
}

// The workers share one prune a second: another call within the interval
// leaves an expired task queued, and one after it drops it.
func TestPoolPrunesAboutOnceASecond(t *testing.T) {
	broker := queue.NewBroker(16)
	pool := NewPool(NewFetcher(nil, nil, 0, time.Second), broker, 2)
	queueExpiring := func(segNo uint64) {
		broker.Push(&queue.SegmentTask{SegNo: segNo, Deadline: time.Now().Add(20 * time.Millisecond)})
		time.Sleep(40 * time.Millisecond)
	}

	pool.pruneHeld() // the first call prunes: nothing is queued yet
	queueExpiring(1)
	pool.pruneHeld()
	if broker.Dropped() != 0 {
		t.Fatalf("pruned again within a second: dropped %d", broker.Dropped())
	}
	pool.lastPrune.Store(time.Now().Add(-2 * time.Second).UnixNano())
	pool.pruneHeld()
	if broker.Dropped() != 1 || broker.Len() != 0 {
		t.Errorf("after the interval: dropped %d, queued %d, want 1 and 0", broker.Dropped(), broker.Len())
	}
}
