package channel

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMediaHoldCancels(t *testing.T) {
	g := newMediaGate(nil)
	release, err := g.hold(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan error, 1)
	go func() {
		_, err := g.hold(ctx)
		got <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("hold = %v, want context.Canceled", err)
		}
	case <-time.After(50 * time.Millisecond):
		t.Fatal("a cancelled hold kept waiting for the holder")
	}
}

func TestMediaExclusiveWithoutProcessorWaitsForHolder(t *testing.T) {
	g := newMediaGate(nil)
	release, err := g.hold(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- g.exclusive(context.Background(), func() error { close(ran); return nil })
	}()
	select {
	case <-ran:
		t.Fatal("exclusive ran while the gate was held")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exclusive = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("exclusive did not run after the release")
	}
	select {
	case <-ran:
	default:
		t.Fatal("exclusive returned without running fn")
	}
}
