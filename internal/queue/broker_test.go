package queue

import (
	"testing"
	"time"
)

func makeTask(segNo uint64, priority int) *SegmentTask {
	return &SegmentTask{
		ChannelID: "ch",
		PeriodID:  "p0",
		ASID:      "a0",
		RepID:     "r0",
		SegNo:     segNo,
		Priority:  priority,
	}
}

func TestBroker_PriorityOrder(t *testing.T) {
	b := NewBroker(0)
	b.Push(makeTask(3, 3))
	b.Push(makeTask(1, 1))
	b.Push(makeTask(2, 2))

	for want := uint64(1); want <= 3; want++ {
		got := b.Pop()
		if got == nil {
			t.Fatalf("Pop returned nil, want SegNo=%d", want)
		}
		if got.SegNo != want {
			t.Errorf("Pop SegNo=%d, want %d", got.SegNo, want)
		}
	}
}

func TestBroker_DuplicateIgnored(t *testing.T) {
	b := NewBroker(0)
	b.Push(makeTask(1, 1))
	b.Push(makeTask(1, 1)) // same key, should be ignored
	if b.Len() != 1 {
		t.Errorf("expected queue length 1 after duplicate push, got %d", b.Len())
	}
	// A deduplicated push loses no work, so it must not count as a drop —
	// otherwise every HLS backfill re-push would look like data loss.
	if got := b.Dropped(); got != 0 {
		t.Errorf("Dropped() = %d after a duplicate push, want 0", got)
	}
}

func TestBroker_ExpiredDropped(t *testing.T) {
	b := NewBroker(0)
	t1 := makeTask(1, 1)
	t1.Deadline = time.Now().Add(-time.Second) // already expired
	b.Push(t1)

	got := b.Pop()
	if got != nil {
		t.Errorf("expected nil from Pop on expired task, got SegNo=%d", got.SegNo)
	}
	if got := b.Dropped(); got != 1 {
		t.Errorf("Dropped() = %d after pushing an expired task, want 1", got)
	}
}

func TestBroker_Requeue_Backoff(t *testing.T) {
	b := NewBroker(0)
	task := makeTask(1, 0)
	b.Push(task)
	attempt := b.Pop()
	if task == nil {
		t.Fatal("initial Pop returned nil")
	}

	// Requeue with 1s backoff.
	const maxRetries = 3
	const backoff = time.Second
	ok := attempt.Retry(maxRetries, backoff)
	if !ok {
		t.Fatal("Requeue returned false unexpectedly")
	}

	// Task should not be immediately available.
	got := b.Pop()
	if got != nil {
		t.Errorf("expected nil from Pop during backoff, got SegNo=%d", got.SegNo)
	}
}

func TestBroker_MaxSize_Eviction(t *testing.T) {
	b := NewBroker(2)
	b.Push(makeTask(1, 1)) // high priority (lower number)
	b.Push(makeTask(2, 2))
	// Adding a third, higher-priority task should evict the worst (priority=2).
	b.Push(makeTask(3, 0))

	if b.Len() != 2 {
		t.Fatalf("expected queue length 2 after eviction, got %d", b.Len())
	}

	// Pop order should be: SegNo=3 (priority 0), then SegNo=1 (priority 1).
	first := b.Pop()
	if first == nil || first.SegNo != 3 {
		t.Errorf("first Pop: want SegNo=3, got %v", first)
	}
	second := b.Pop()
	if second == nil || second.SegNo != 1 {
		t.Errorf("second Pop: want SegNo=1, got %v", second)
	}
	// SegNo=2 should have been evicted.
	if b.Pop() != nil {
		t.Error("expected empty queue after eviction scenario")
	}
	if got := b.Dropped(); got != 1 {
		t.Errorf("Dropped() = %d after evicting one task, want 1", got)
	}
}

// TestBroker_DroppedCountsEveryAbandonment enumerates the ways a task can be
// discarded without ever being fetched. The progress UI subtracts nothing and
// explains nothing on its own: this counter is the only thing that distinguishes
// "still downloading" from "stalled at 97% because 40 segments were thrown away".
func TestBroker_DroppedCountsEveryAbandonment(t *testing.T) {
	t.Run("expired on push", func(t *testing.T) {
		b := NewBroker(0)
		task := makeTask(1, 1)
		task.Deadline = time.Now().Add(-time.Second)
		b.Push(task)
		if got := b.Dropped(); got != 1 {
			t.Errorf("Dropped() = %d, want 1", got)
		}
	})

	t.Run("expired between push and pop", func(t *testing.T) {
		// Valid when queued, stale by the time a worker got to it. Broker.Pop
		// skips it with a bare continue, so nothing else records this loss.
		b := NewBroker(0)
		task := makeTask(1, 1)
		task.Deadline = time.Now().Add(time.Hour)
		b.Push(task)
		if got := b.Dropped(); got != 0 {
			t.Fatalf("Dropped() = %d before expiry, want 0", got)
		}
		task.Deadline = time.Now().Add(-time.Second) // the broker holds this pointer
		if got := b.Pop(); got != nil {
			t.Fatalf("Pop returned SegNo=%d, want nil for an expired task", got.SegNo)
		}
		if got := b.Dropped(); got != 1 {
			t.Errorf("Dropped() = %d, want 1", got)
		}
	})

	t.Run("evicted to stay under capacity", func(t *testing.T) {
		b := NewBroker(1)
		b.Push(makeTask(1, 5))
		b.Push(makeTask(2, 0)) // more urgent: evicts SegNo 1
		if got := b.Dropped(); got != 1 {
			t.Errorf("Dropped() = %d, want 1", got)
		}
	})

	t.Run("new task less urgent than everything queued", func(t *testing.T) {
		b := NewBroker(1)
		b.Push(makeTask(1, 0))
		b.Push(makeTask(2, 9)) // rejected outright
		if got := b.Dropped(); got != 1 {
			t.Errorf("Dropped() = %d, want 1", got)
		}
		if b.Len() != 1 {
			t.Errorf("Len = %d, want 1", b.Len())
		}
	})

	t.Run("out of retries", func(t *testing.T) {
		b := NewBroker(0)
		b.Push(makeTask(1, 0))
		task := b.Pop()
		if ok := task.Retry(1, time.Millisecond); !ok {
			t.Fatal("first Requeue returned false, want true")
		}
		if got := b.Dropped(); got != 0 {
			t.Fatalf("Dropped() = %d after a retry within budget, want 0", got)
		}
		task.NextRetry = time.Time{}
		task = b.Pop()
		if ok := task.Retry(1, time.Millisecond); ok {
			t.Fatal("Requeue past maxRetries returned true, want false")
		}
		if got := b.Dropped(); got != 1 {
			t.Errorf("Dropped() = %d, want 1", got)
		}
	})

	t.Run("requeue of an expired task", func(t *testing.T) {
		b := NewBroker(0)
		task := makeTask(1, 0)
		b.Push(task)
		attempt := b.Pop()
		task.Deadline = time.Now().Add(-time.Second)
		if ok := attempt.Retry(5, time.Millisecond); ok {
			t.Fatal("Requeue of an expired task returned true, want false")
		}
		if got := b.Dropped(); got != 1 {
			t.Errorf("Dropped() = %d, want 1", got)
		}
	})

	t.Run("a normal push and pop drops nothing", func(t *testing.T) {
		b := NewBroker(0)
		b.Push(makeTask(1, 0))
		if got := b.Pop(); got == nil {
			t.Fatal("Pop returned nil for a healthy task")
		}
		if got := b.Dropped(); got != 0 {
			t.Errorf("Dropped() = %d on the happy path, want 0", got)
		}
	})
}

// A popped task has left the queue but is not finished: it is being fetched, or
// waiting in the result channel, or being written to disk. Callers that ask
// "is the ingest done" must not mistake an empty queue for completed work — a
// VOD transition that fires here rebuilds from disk and loses whatever had not
// landed yet.
func TestBrokerIdleAccountsForWorkInFlight(t *testing.T) {
	b := NewBroker(0)
	if !b.Idle() {
		t.Fatal("a fresh broker with no work is not idle")
	}

	b.Push(makeTask(1, 1))
	if b.Idle() {
		t.Error("broker with a queued task reports idle")
	}

	task := b.Pop()
	if task == nil {
		t.Fatal("Pop returned nil")
	}
	if b.Len() != 0 {
		t.Fatalf("Len = %d after popping the only task, want 0", b.Len())
	}
	if b.Idle() {
		t.Error("broker reports idle while a popped task is still in flight — " +
			"this is the state that loses segments in the VOD transition")
	}

	task.Finish()
	if !b.Idle() {
		t.Error("broker is not idle after its only task was released")
	}
}

// A task the processor hands back for retry is queued again, so the broker must
// never look idle across the handover. Retry atomically replaces the in-flight
// attempt with queued work; a redundant Finish cannot consume that work.
func TestBrokerNotIdleAcrossRequeue(t *testing.T) {
	b := NewBroker(0)
	b.Push(makeTask(1, 1))

	task := b.Pop()
	if task == nil {
		t.Fatal("Pop returned nil")
	}
	if !task.Retry(3, time.Millisecond) {
		t.Fatal("Requeue discarded a task with retries left")
	}
	if b.Idle() {
		t.Error("broker reports idle with a requeued task still pending")
	}

	task.Finish()
	if b.Idle() {
		t.Error("broker reports idle after releasing a task it had requeued: " +
			"the task is still in the queue")
	}
}

// Retries exhausted: the task is discarded rather than requeued, so once the
// retry call returns there is genuinely nothing left.
func TestBrokerIdleAfterRequeueDiscardsTask(t *testing.T) {
	b := NewBroker(0)
	b.Push(makeTask(1, 1))

	task := b.Pop()
	if task == nil {
		t.Fatal("Pop returned nil")
	}
	// Requeue discards once Retries exceeds the budget, so spend it first.
	task.Retries = 3
	if task.Retry(1, time.Millisecond) {
		t.Fatal("Requeue kept a task that was out of retries")
	}

	task.Finish()
	if !b.Idle() {
		t.Error("broker is not idle after its only task was discarded")
	}
}

// PruneExpired removes what Pop would drop, counts it as Pop does, and
// leaves everything else queued, still in priority order: a task with no
// deadline never expires. The priorities are laid out so that removing the
// root and a leaf of the heap without restoring it would change the order.
func TestBroker_PruneExpired(t *testing.T) {
	b := NewBroker(0)
	now := time.Now()
	for _, tc := range []struct {
		segNo    uint64
		priority int
		deadline time.Time
	}{
		{1, 1, now.Add(time.Second)},     // expired by the pruning time below
		{2, 5, now.Add(time.Hour)},       // not yet
		{3, 2, time.Time{}},              // never
		{4, 3, now.Add(time.Hour)},       // not yet
		{5, 4, now.Add(2 * time.Second)}, // expired by the pruning time below
	} {
		task := makeTask(tc.segNo, tc.priority)
		task.Deadline = tc.deadline
		b.Push(task)
	}

	b.PruneExpired(now.Add(10 * time.Second))

	if got := b.Dropped(); got != 2 {
		t.Errorf("Dropped() = %d, want 2", got)
	}
	if got := b.Len(); got != 3 {
		t.Fatalf("Len() = %d, want 3", got)
	}
	for _, want := range []uint64{3, 4, 2} {
		a := b.Pop()
		if a == nil || a.SegNo != want {
			t.Fatalf("Pop after prune = %v, want segment %d", a, want)
		}
		a.Finish()
	}
	// A pruned task's key is free again.
	if !b.Push(makeTask(1, 1)) {
		t.Error("a pruned task could not be queued again")
	}
}

// With nothing expired PruneExpired changes nothing, and it is safe on an
// empty queue.
func TestBroker_PruneExpiredKeepsWhatIsLive(t *testing.T) {
	b := NewBroker(0)
	b.PruneExpired(time.Now())
	b.Push(makeTask(1, 1))
	late := makeTask(2, 2)
	late.Deadline = time.Now().Add(time.Hour)
	b.Push(late)
	b.PruneExpired(time.Now())
	if b.Len() != 2 || b.Dropped() != 0 {
		t.Errorf("Len() = %d, Dropped() = %d, want 2 and 0", b.Len(), b.Dropped())
	}
}
