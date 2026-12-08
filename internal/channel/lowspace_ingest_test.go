package channel

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gocfg "github.com/a840817a/sluice/internal/config"
)

// holdConfig is a gateway config whose stop level is 1000 bytes.
func holdConfig(t *testing.T) gocfg.Config {
	t.Helper()
	cfg := configForTest(t)
	cfg.Store.LowSpace = gocfg.LowSpaceConfig{WarnBytes: 5000, StopBytes: 1000}
	return cfg
}

func fixedSpace(free uint64) func(string) (uint64, uint64, error) {
	return func(string) (uint64, uint64, error) { return free, 1 << 40, nil }
}

// A channel's ingest is held only while it ingests: in Live and Static
// ingesting, and never in Transitioning, VOD or VOD failed, which must drain
// what they admitted or serve what they hold.
func TestIngestHeldByMode(t *testing.T) {
	m := newTestManager(t, holdConfig(t))
	rt := completeRuntime(t, "c", Config{SourceURL: "http://127.0.0.1:1/m.m3u8", SourceType: SourceHLS})
	m.lowSpace.Observe(500, 0, nil)
	for _, tc := range []struct {
		mode ChannelMode
		held bool
	}{
		{ModeLive, true}, {ModeStaticIngesting, true},
		{ModeTransitioning, false}, {ModeVOD, false}, {ModeVODFailed, false},
	} {
		rt.modes.begin(tc.mode, false, 0)
		if got := m.ingestHeld(rt); got != tc.held {
			t.Errorf("held space, %s: ingestHeld = %v, want %v", tc.mode, got, tc.held)
		}
		if got := m.ingestHold(rt) != nil; got != tc.held {
			t.Errorf("held space, %s: ingest_hold present = %v, want %v", tc.mode, got, tc.held)
		}
	}

	m.lowSpace.Observe(1<<30, 0, nil)
	rt.modes.begin(ModeLive, false, 0)
	if m.ingestHeld(rt) || m.ingestHold(rt) != nil {
		t.Error("a live channel is held with room on the disk")
	}
	// Warned is not held.
	m.lowSpace.Observe(3000, 0, nil)
	if m.ingestHeld(rt) || m.ingestHold(rt) != nil {
		t.Error("a live channel is held in the warn state")
	}
}

// The status of a held channel says why, since when, and what free space
// resumes it.
func TestIngestHoldReport(t *testing.T) {
	m := newTestManager(t, holdConfig(t))
	rt := completeRuntime(t, "c", Config{SourceURL: "http://127.0.0.1:1/m.m3u8", SourceType: SourceHLS})
	m.lowSpace.Observe(700, 0, nil)
	hold := m.ingestHold(rt)
	if hold == nil || hold.Reason != "low_disk_space" || hold.FreeBytes != 700 ||
		hold.ResumeAtBytes != 2000 || hold.Since.IsZero() {
		t.Fatalf("ingest_hold = %+v", hold)
	}
	m.lowSpace.Observe(900, 0, nil)
	if got := m.ingestHold(rt); got == nil || got.FreeBytes != 900 || !got.Since.Equal(hold.Since) {
		t.Errorf("a later reading below resume: ingest_hold = %+v, want free 900 and the same since", got)
	}
}

// A gateway booted with free space below the stop level holds its channels
// before they fetch or write a segment, and ingests once the space is back.
func TestBootBelowStopHoldsBeforeAnythingIsFetched(t *testing.T) {
	var fetched int32
	origin := startSlowHLSOrigin(t, 3, 0, &fetched)
	m := newTestManager(t, holdConfig(t))
	m.SetSpaceFunc(fixedSpace(500))
	if err := m.store.Put("c", Config{SourceURL: origin.URL + "/master.m3u8", SourceType: SourceHLS, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Boot(ctx)
	t.Cleanup(m.StopAll)

	info, ok := m.Channel("c")
	if !ok || !info.Status.Running || info.Status.IngestHold == nil {
		t.Fatalf("channel right after Boot: %+v", info.Status)
	}
	time.Sleep(time.Second)
	if n := atomic.LoadInt32(&fetched); n != 0 {
		t.Fatalf("%d segments were requested while held", n)
	}
	// The source's own small state file may be written; no media is.
	for _, file := range filesUnder(t, filepath.Join(m.gwCfg.Store.DataDir, "c")) {
		if strings.HasPrefix(file, "periods"+string(filepath.Separator)) {
			t.Fatalf("a held channel wrote %s", file)
		}
	}

	m.SetSpaceFunc(fixedSpace(1 << 30))
	m.RefreshSpace()
	eventuallyUsage(t, "the released channel to fetch its segments", func() bool { return atomic.LoadInt32(&fetched) >= 3 })
	if info, _ := m.Channel("c"); info.Status.IngestHold != nil {
		t.Errorf("ingest_hold = %+v after the space recovered", info.Status.IngestHold)
	}
}

// A space function that always fails, as on a platform that cannot read the
// space, never engages the hold.
func TestSpaceUnknownNeverHolds(t *testing.T) {
	var fetched int32
	origin := startSlowHLSOrigin(t, 3, 0, &fetched)
	m := newTestManager(t, holdConfig(t))
	m.SetSpaceFunc(func(string) (uint64, uint64, error) { return 0, 0, errors.New("unsupported") })
	if err := m.store.Put("c", Config{SourceURL: origin.URL + "/master.m3u8", SourceType: SourceHLS, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Boot(ctx)
	t.Cleanup(m.StopAll)
	for i := 0; i < 3; i++ {
		m.RefreshSpace()
	}

	if m.lowSpace.Held() || m.LowSpace().State != "ok" {
		t.Fatalf("low space = %+v, want ok", m.LowSpace())
	}
	eventuallyUsage(t, "ingest to fetch its segments", func() bool { return atomic.LoadInt32(&fetched) >= 3 })
	if info, _ := m.Channel("c"); info.Status.IngestHold != nil {
		t.Errorf("ingest_hold = %+v with the space unknown", info.Status.IngestHold)
	}
}

// Boot reads the space itself, and waits for the reading, before it starts any
// channel: a space function that blocks keeps Boot from returning, so no
// channel can have started and fetched before the hold knew the space.
func TestBootTakesItsOwnReadingBeforeStartingChannels(t *testing.T) {
	m := newTestManager(t, holdConfig(t))
	if err := m.store.Put("c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	m.SetSpaceFunc(func(string) (uint64, uint64, error) {
		once.Do(func() { close(entered) })
		<-release
		return 500, 1 << 40, nil
	})
	t.Cleanup(m.StopAll)
	// Registered after StopAll, so it runs first: the readers must not stay
	// blocked while StopAll waits for the tracker.
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { m.Boot(ctx); close(done) }()

	<-entered
	select {
	case <-done:
		t.Fatal("Boot returned before the space reading it waits for was given")
	case <-time.After(300 * time.Millisecond):
	}
	if m.running("c") != nil {
		t.Error("a channel started before the first reading")
	}

	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Boot did not return after the reading")
	}
	if info, _ := m.Channel("c"); info.Status.IngestHold == nil {
		t.Errorf("channel status after Boot: %+v, want it held", info.Status)
	}
}
