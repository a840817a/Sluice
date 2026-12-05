package dashdecrypt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/store"
)

// settlement is one call of Hooks.Settled.
type settlement struct {
	as  ASKey
	err error
}

// runConverter runs r's converter (Run) until the test ends, sending each
// settlement on the returned channel after check has looked at it. The
// returned stop ends the converter and waits for Run to return.
func runConverter(t *testing.T, r *Registry, listed ListedReps, exclusive Exclusive, check func(settlement)) (<-chan settlement, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	settled := make(chan settlement, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, Hooks{Listed: listed, Exclusive: exclusive, Settled: func(as ASKey, err error) {
			s := settlement{as, err}
			if check != nil {
				check(s)
			}
			settled <- s
		}})
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return once its context ended")
		}
	}
	t.Cleanup(stop)
	return settled, stop
}

func awaitSettlement(t *testing.T, settled <-chan settlement) settlement {
	t.Helper()
	select {
	case s := <-settled:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("the converter never settled an AdaptationSet")
		return settlement{}
	}
}

// heldRegistryLock names a lock of r that its caller holds, or is "" if it
// holds none: a hook (settled, FetchBack) is called outside all of them.
// Each lock is taken from another goroutine. One that another of Run's
// goroutines holds for a moment (the converter listing, the flusher) is
// taken once released; one the caller holds is never taken while the caller
// waits here. A TryLock cannot tell the two apart and failed at random.
func heldRegistryLock(r *Registry, as ASKey) string {
	if !takes(r.mu.Lock, r.mu.Unlock) {
		return "mu"
	}
	if !takes(r.locksMu.Lock, r.locksMu.Unlock) {
		return "locksMu"
	}
	r.locksMu.Lock()
	l, il := r.locks[as], r.initLocks[as]
	r.locksMu.Unlock()
	if l != nil && !takes(l.Lock, l.Unlock) {
		return "the AdaptationSet lock"
	}
	if il != nil && !takes(il.Lock, il.Unlock) {
		return "the init lock"
	}
	return ""
}

// takes reports whether another goroutine takes a lock within two seconds.
// One that does not keeps waiting and releases it once it gets it.
func takes(lock, unlock func()) bool {
	got := make(chan struct{})
	go func() {
		lock()
		close(got)
		unlock()
	}()
	select {
	case <-got:
		return true
	case <-time.After(2 * time.Second):
		return false
	}
}

// A converted AdaptationSet is settled once it is swapped in and nothing of
// the conversion is left in staging, with no registry lock held, so
// whoever is told can read it as served.
func TestRunSettlesAfterStagingIsRemoved(t *testing.T) {
	dataDir := t.TempDir()
	loc := storeCiphertextAudio(t, dataDir, 1)
	r := loadedRegistry(t, dataDir, audioKey)
	settled, _ := runConverter(t, r, nil, run, func(s settlement) {
		if l := heldRegistryLock(r, s.as); l != "" {
			t.Errorf("settled was called holding the registry's %s", l)
			return
		}
		if _, err := os.Stat(filepath.Join(store.ChannelDir(dataDir, "c"), StagingDirName)); !os.IsNotExist(err) {
			t.Errorf("staging still exists when the conversion is settled: %v", err)
		}
		if _, err := os.Stat(filepath.Join(loc.ASDir(), StateFileName)); err != nil {
			t.Errorf("the converted AdaptationSet is not swapped in when settled: %v", err)
		}
		if !r.isDecrypted(s.as) {
			t.Error("the registry does not treat the settled AdaptationSet as decrypted")
		}
	})
	s := awaitSettlement(t, settled)
	if s.as != (ASKey{"p0", "1"}) || s.err != nil {
		t.Errorf("settled %+v, %v; want the audio AdaptationSet, converted", s.as, s.err)
	}
}

// A failed conversion is settled with its error once its warning is
// recorded, and is not tried again until a key is added.
func TestRunSettlesAFailure(t *testing.T) {
	dataDir := t.TempDir()
	storeCiphertextAudio(t, dataDir, 1)
	r := loadedRegistry(t, dataDir, audioKey)
	refused := errors.New("refused")
	var attempts atomic.Int32
	exclusive := func(context.Context, func() error) error {
		attempts.Add(1)
		return refused
	}
	settled, _ := runConverter(t, r, nil, exclusive, func(s settlement) {
		if l := heldRegistryLock(r, s.as); l != "" {
			t.Errorf("settled was called holding the registry's %s", l)
			return
		}
		ws := r.Warnings(nil, true)
		if len(ws) != 1 || ws[0].Kind != KindConversionFailed {
			t.Errorf("warnings when the failure is settled = %+v, want conversion_failed", ws)
		}
	})
	s := awaitSettlement(t, settled)
	if s.as != (ASKey{"p0", "1"}) || !errors.Is(s.err, refused) {
		t.Errorf("settled %+v, %v; want the audio AdaptationSet with the failure", s.as, s.err)
	}
	r.Reconsider()
	select {
	case s := <-settled:
		t.Errorf("a failed AdaptationSet was tried again without a new key: %+v", s)
	case <-time.After(200 * time.Millisecond):
	}
	if n := attempts.Load(); n != 1 {
		t.Errorf("%d attempts, want 1", n)
	}
}

// Before the channel has read the MPD that lists its representations,
// nothing is converted: one it lists may not be stored yet. Reconsider
// makes the converter look again once it has.
func TestRunWaitsForTheListing(t *testing.T) {
	dataDir := t.TempDir()
	storeCiphertextAudio(t, dataDir, 1)
	r := loadedRegistry(t, dataDir, audioKey)
	var known atomic.Bool
	listed := func(ASKey) ([]string, bool) {
		if !known.Load() {
			return nil, false
		}
		return []string{"a0"}, true
	}
	settled, _ := runConverter(t, r, listed, run, nil)
	select {
	case s := <-settled:
		t.Fatalf("settled %+v before the MPD was read", s)
	case <-time.After(200 * time.Millisecond):
	}
	known.Store(true)
	r.Reconsider()
	if s := awaitSettlement(t, settled); s.as != (ASKey{"p0", "1"}) || s.err != nil {
		t.Errorf("settled %+v, %v once the MPD lists a0; want the audio AdaptationSet, converted", s.as, s.err)
	}
}

// The converter returns once its context ends, whether it is waiting for
// a wake-up or for exclusive access, and a conversion the end interrupts is
// not settled.
func TestRunReturnsWhenStopped(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		r := loadedRegistry(t, t.TempDir(), audioKey)
		_, stop := runConverter(t, r, nil, run, nil)
		stop()
	})
	t.Run("waiting for exclusive access", func(t *testing.T) {
		dataDir := t.TempDir()
		storeCiphertextAudio(t, dataDir, 1)
		r := loadedRegistry(t, dataDir, audioKey)
		waiting := make(chan struct{})
		exclusive := func(ctx context.Context, _ func() error) error {
			close(waiting)
			<-ctx.Done()
			return ctx.Err()
		}
		settled, stop := runConverter(t, r, nil, exclusive, nil)
		<-waiting
		stop()
		select {
		case s := <-settled:
			t.Errorf("an interrupted conversion was settled: %+v", s)
		default:
		}
		if ws := r.Warnings(nil, true); len(ws) != 0 {
			t.Errorf("warnings = %+v, want none for an interrupted conversion", ws)
		}
	})
}
