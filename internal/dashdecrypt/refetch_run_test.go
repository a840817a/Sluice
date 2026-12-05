package dashdecrypt

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/queue"
)

// refetchRun is a Run of a registry whose refetch hands what it plans to a
// recording FetchBack.
type refetchRun struct {
	// handed receives the segment numbers of each FetchBack call.
	handed chan []uint64
	// plans counts the plans, by the calls of VODStarts.
	plans atomic.Int32
	stop  func()
}

// runRefetch runs r until the test ends, with its VOD served once served
// is closed. Each FetchBack call is checked, recorded on handed, and
// answered with what fetchBack returns.
func runRefetch(t *testing.T, r *Registry, served <-chan struct{}, fetchBack func([]*queue.SegmentTask) []*queue.SegmentTask) *refetchRun {
	t.Helper()
	rr := &refetchRun{handed: make(chan []uint64, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, Hooks{
			Exclusive: run,
			Settled:   func(ASKey, error) {},
			VODServed: served,
			VODStarts: func() map[string]float64 {
				rr.plans.Add(1)
				return nil
			},
			FetchBack: func(fctx context.Context, tasks []*queue.SegmentTask) []*queue.SegmentTask {
				if l := heldRegistryLock(r, ASKey{"p0", "0"}); l != "" {
					t.Errorf("FetchBack was called holding the registry's %s", l)
				}
				if fctx.Err() != nil {
					t.Error("FetchBack was called after its context ended")
				}
				rr.handed <- segNos(tasks)
				return fetchBack(tasks)
			},
		})
	}()
	rr.stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return once its context ended")
		}
	}
	t.Cleanup(rr.stop)
	return rr
}

func (rr *refetchRun) await(t *testing.T) []uint64 {
	t.Helper()
	select {
	case got := <-rr.handed:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("the refetch handed nothing over")
		return nil
	}
}

func (rr *refetchRun) none(t *testing.T, why string) {
	t.Helper()
	select {
	case got := <-rr.handed:
		t.Errorf("handed over %v %s", got, why)
	case <-time.After(200 * time.Millisecond):
	}
}

// fetchable returns a registry, loaded with missingKey, that recorded
// segments from..to of v0 as withheld for it before it was held: what a
// channel started after the key was added has to fetch back.
func fetchable(t *testing.T, from, to uint64) *Registry {
	t.Helper()
	dir := t.TempDir()
	r := storedVideo(t, dir, videoKey)
	withholdN(t, r, from, to)
	r.Flush()
	return loadedRegistry(t, dir, videoKey, missingKey)
}

func storeAll(tasks []*queue.SegmentTask) []*queue.SegmentTask { return tasks }

func storeNone([]*queue.SegmentTask) []*queue.SegmentTask { return nil }

func servedVOD() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// A channel whose VOD is served, with keys held for withheld segments and
// none added, hands them over once, at start, and what came back stored
// leaves the records.
func TestRefetchHandsOverAtStart(t *testing.T) {
	r := fetchable(t, 1, 3)
	rr := runRefetch(t, r, servedVOD(), storeAll)
	if got := rr.await(t); !slices.Equal(got, []uint64{1, 2, 3}) {
		t.Errorf("handed over %v, want 1 to 3", got)
	}
	rr.none(t, "again without a key added")
	rr.stop()
	if got := rr.plans.Load(); got != 1 {
		t.Errorf("%d plans, want 1", got)
	}
	if got := recorded(r); len(got) != 0 {
		t.Errorf("recorded %v after they were stored, want none", got)
	}
}

// Nothing is handed over before the VOD is served: the plan waits for it.
func TestRefetchWaitsForTheVOD(t *testing.T) {
	vod := make(chan struct{})
	rr := runRefetch(t, fetchable(t, 1, 3), vod, storeNone)
	rr.none(t, "before the VOD was served")
	if got := rr.plans.Load(); got != 0 {
		t.Errorf("%d plans before the VOD was served, want 0", got)
	}
	close(vod)
	if got := rr.await(t); !slices.Equal(got, []uint64{1, 2, 3}) {
		t.Errorf("handed over %v once served, want 1 to 3", got)
	}
}

// A channel stopped before its VOD is served never fetches back, and Run
// returns.
func TestRefetchStoppedBeforeTheVOD(t *testing.T) {
	rr := runRefetch(t, fetchable(t, 1, 3), make(chan struct{}), storeNone)
	rr.stop()
	select {
	case got := <-rr.handed:
		t.Errorf("handed over %v though stopped before the VOD was served", got)
	default:
	}
	if got := rr.plans.Load(); got != 0 {
		t.Errorf("%d plans, want 0", got)
	}
}

// Adding a key hands over exactly the withheld segments it unblocks.
func TestAddKeysHandsOverWhatItUnblocks(t *testing.T) {
	r := fetchable(t, 1, 2)
	video, rot := mustKey(t, videoKey), mustKey(t, rotKey)
	if err := r.DecryptSegment(segTask(5), rotated(t, videoRep, "seg-1.m4s", video, rot)); err == nil {
		t.Fatal("decrypted without the rotation key")
	}
	rr := runRefetch(t, r, servedVOD(), storeAll)
	if got := rr.await(t); !slices.Equal(got, []uint64{1, 2}) {
		t.Fatalf("handed over %v at start, want 1 and 2: 5 still lacks its key", got)
	}
	r.AddKeys([]cenc.Key{rot}, nil)
	if got := rr.await(t); !slices.Equal(got, []uint64{5}) {
		t.Errorf("handed over %v once its key was added, want 5", got)
	}
}

// What FetchBack does not return as stored stays recorded and is handed
// over again at the next wake-up; returning nil keeps all of it.
func TestRefetchKeepsWhatWasNotStored(t *testing.T) {
	r := fetchable(t, 1, 3)
	calls := 0
	rr := runRefetch(t, r, servedVOD(), func(tasks []*queue.SegmentTask) []*queue.SegmentTask {
		if calls++; calls == 1 {
			return tasks[:1]
		}
		return nil
	})
	if got := rr.await(t); !slices.Equal(got, []uint64{1, 2, 3}) {
		t.Fatalf("handed over %v at start, want 1 to 3", got)
	}
	unrelated := mustKey(t, rotKey)
	r.AddKeys([]cenc.Key{unrelated}, nil)
	if got := rr.await(t); !slices.Equal(got, []uint64{2, 3}) {
		t.Errorf("handed over %v after 1 was stored, want 2 and 3", got)
	}
	r.AddKeys([]cenc.Key{unrelated}, nil)
	if got := rr.await(t); !slices.Equal(got, []uint64{2, 3}) {
		t.Errorf("handed over %v after nothing was stored, want 2 and 3", got)
	}
	if got := recorded(r); !slices.Equal(got, []uint64{2, 3}) {
		t.Errorf("recorded %v, want 2 and 3", got)
	}
}

// Keys added twice while a FetchBack runs cost one more plan, not two.
func TestRefetchCoalescesWakeUps(t *testing.T) {
	r := fetchable(t, 1, 3)
	release := make(chan struct{})
	calls := 0
	rr := runRefetch(t, r, servedVOD(), func([]*queue.SegmentTask) []*queue.SegmentTask {
		if calls++; calls == 1 {
			<-release
		}
		return nil
	})
	rr.await(t)
	r.AddKeys([]cenc.Key{mustKey(t, rotKey)}, nil)
	r.AddKeys([]cenc.Key{mustKey(t, audioKey)}, nil)
	close(release)
	if got := rr.await(t); !slices.Equal(got, []uint64{1, 2, 3}) {
		t.Errorf("handed over %v after the wake-ups, want 1 to 3", got)
	}
	rr.none(t, "a third time")
	if got := rr.plans.Load(); got != 2 {
		t.Errorf("%d plans, want 2", got)
	}
}
