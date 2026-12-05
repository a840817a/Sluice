package channel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/export"
)

// configForTest returns a gateway config rooted at a temp data dir, so a
// started channel writes nothing outside the test.
func configForTest(t *testing.T) gocfg.Config {
	t.Helper()
	return gocfg.Config{
		Server: gocfg.ServerConfig{BaseURL: "http://gw.test"},
		Store:  gocfg.StoreConfig{DataDir: t.TempDir()},
		Worker: gocfg.WorkerConfig{FetchWorkers: 1, MaxRetriesStatic: 1},
		Window: gocfg.WindowConfig{Depth: time.Hour},
	}
}

// deadChannel points at a port nothing listens on. Discovery fails and retries
// with backoff, which is what we want: the lifecycle is exercised without any
// real origin, and the ingest goroutines are genuinely running.
func deadChannel() Config {
	return Config{
		SourceURL:  "http://127.0.0.1:1/index.m3u8",
		SourceType: SourceHLS,
		Enabled:    true,
	}
}

func TestManagerStartIsIdempotent(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)

	rt1, err := m.startForTest(context.Background(), "ch1", deadChannel())
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	rt2, err := m.startForTest(context.Background(), "ch1", deadChannel())
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if rt1 != rt2 {
		t.Error("starting the same channel twice produced two runtimes; Start must be idempotent")
	}
	if got := m.running("ch1"); got != rt1 {
		t.Error("Get returned a different runtime than Start")
	}
}

func TestManagerStopRemovesChannel(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)

	if _, err := m.startForTest(context.Background(), "ch1", deadChannel()); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := m.Stop("ch1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := m.running("ch1"); got != nil {
		t.Error("Get returned a runtime after Stop")
	}
	if err := m.Stop("ch1"); err == nil {
		t.Error("stopping an already-stopped channel returned nil error, want an error")
	}
	if got := runningStatuses(m); len(got) != 0 {
		t.Errorf("Status reported %d channels after Stop, want 0", len(got))
	}
}

// Stop must return promptly.
//
// Today Stop only cancels the context and returns, so this bound is slack. It
// is asserted now because the known fix for the restart-drain bug makes Stop
// join the ingest goroutines, and joining is exactly how a deadlock gets
// introduced. Without a bound the suite would hang instead of failing, which is
// far harder to diagnose than a red test.
func TestManagerStopReturnsPromptly(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)

	if _, err := m.startForTest(context.Background(), "ch1", deadChannel()); err != nil {
		t.Fatalf("start: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- m.Stop("ch1") }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return within 5s")
	}
}

func TestManagerStopAllClearsEveryChannel(t *testing.T) {
	m := newTestManager(t, configForTest(t))

	for _, id := range []string{"ch1", "ch2", "ch3"} {
		if _, err := m.startForTest(context.Background(), id, deadChannel()); err != nil {
			t.Fatalf("start %s: %v", id, err)
		}
	}
	if got := runningStatuses(m); len(got) != 3 {
		t.Fatalf("started 3 channels, Status reports %d", len(got))
	}

	done := make(chan struct{})
	go func() { m.StopAll(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StopAll did not return within 5s")
	}

	if got := runningStatuses(m); len(got) != 0 {
		t.Errorf("Status reports %d channels after StopAll, want 0", len(got))
	}
	for _, id := range []string{"ch1", "ch2", "ch3"} {
		if m.running(id) != nil {
			t.Errorf("%s still present after StopAll", id)
		}
	}
}

func TestManagerStartsWithAStore(t *testing.T) {
	cfg := configForTest(t)
	store, err := NewStore(filepath.Join(cfg.Store.DataDir, "channels.json"))
	if err != nil {
		t.Fatalf("store init: %v", err)
	}
	m := NewManager(cfg, store)
	t.Cleanup(m.StopAll)

	if _, err := m.startForTest(context.Background(), "ch1", deadChannel()); err != nil {
		t.Fatalf("start with a store attached: %v", err)
	}
	if m.running("ch1") == nil {
		t.Error("channel not running after Start")
	}
}

func TestUpdateConfigHotUpdatesRunningChannel(t *testing.T) {
	cfg := configForTest(t)
	store, err := NewStore(filepath.Join(cfg.Store.DataDir, "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(cfg, store)
	t.Cleanup(m.StopAll)

	if err := store.Put("ch1", deadChannel()); err != nil {
		t.Fatal(err)
	}
	rt, err := m.startForTest(context.Background(), "ch1", deadChannel())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	next := deadChannel()
	next.Title = "renamed"
	next.FetchHeaders = []Header{{Name: "X-Token", Value: "rotated"}}

	result, err := m.UpdateConfig(context.Background(), "ch1", next)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if result.Restarted || len(result.RestartFields) != 0 {
		t.Fatalf("result = %+v, want hot update", result)
	}
	if got := m.running("ch1"); got != rt {
		t.Error("hot update replaced the runtime; the channel was restarted")
	}
	if got := rt.Config().Title; got != "renamed" {
		t.Errorf("Title = %q after hot update, want %q", got, "renamed")
	}
	if got := rt.headers.Snapshot()["X-Token"]; got != "rotated" {
		t.Errorf("X-Token = %q after hot update, want %q", got, "rotated")
	}
}

func TestUpdateConfigRestartsFrozenFields(t *testing.T) {
	cfg := configForTest(t)
	store, err := NewStore(filepath.Join(cfg.Store.DataDir, "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(cfg, store)
	t.Cleanup(m.StopAll)

	if err := store.Put("ch1", deadChannel()); err != nil {
		t.Fatal(err)
	}
	rt, err := m.startForTest(context.Background(), "ch1", deadChannel())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	next := deadChannel()
	next.SourceURL = "http://127.0.0.1:2/other.m3u8"

	result, err := m.UpdateConfig(context.Background(), "ch1", next)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if !result.Restarted || len(result.RestartFields) != 1 || result.RestartFields[0] != "source_url" {
		t.Fatalf("result = %+v, want restarted [source_url]", result)
	}
	if got := m.running("ch1"); got == rt || got.Config().SourceURL != next.SourceURL {
		t.Error("frozen edit was not applied by a replacement runtime")
	}
}

func TestUpdateConfigOnMissingChannel(t *testing.T) {
	cfg := configForTest(t)
	store, err := NewStore(filepath.Join(cfg.Store.DataDir, "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(cfg, store)
	t.Cleanup(m.StopAll)

	if _, err := m.UpdateConfig(context.Background(), "nope", deadChannel()); !errors.Is(err, ErrChannelNotFound) {
		t.Errorf("error = %v, want ErrChannelNotFound", err)
	}
}

// Config is swapped by the admin API while HTTP handlers read it. Under -race
// this fails outright if the atomic is ever replaced by a plain field.
func TestConfigSwapIsRaceFree(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)

	rt, err := m.startForTest(context.Background(), "ch1", deadChannel())
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2000; i++ {
			next := deadChannel()
			next.Title = "t"
			rt.setConfig(next)
		}
	}()
	for i := 0; i < 2000; i++ {
		_ = rt.Config().PlayReadyEnabled()
		_ = rt.Config().Title
	}
	<-done
}

// At boot the manager starts what the store enables, and nothing else: not a
// disabled channel, and not one whose ID — hand-edited into channels.json —
// the manager would never have accepted, since the ID becomes a directory
// under the data directory.
func TestStartEnabledStartsWhatTheStoreEnables(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	off := deadChannel()
	off.Enabled = false
	for id, cfg := range map[string]Config{"on": deadChannel(), "off": off, "../escape": deadChannel()} {
		if err := m.store.Put(id, cfg); err != nil {
			t.Fatal(err)
		}
	}

	m.startEnabled(context.Background())

	if m.running("on") == nil {
		t.Error("an enabled channel was not started")
	}
	if m.running("off") != nil {
		t.Error("a disabled channel was started")
	}
	if m.running("../escape") != nil {
		t.Error("a channel with an invalid ID was started")
	}
}

// Create refuses an ID the manager does not accept, before storing anything.
func TestCreateRejectsAnInvalidID(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	for _, id := range []string{"", "../escape", "a/b", "bad id!", strings.Repeat("x", 65)} {
		if err := m.Create(context.Background(), id, deadChannel()); !errors.Is(err, ErrInvalidChannelID) {
			t.Errorf("Create(%q) = %v, want ErrInvalidChannelID", id, err)
		}
		if _, ok := m.Channel(id); ok {
			t.Errorf("Create(%q) stored the channel", id)
		}
	}
	if err := m.Create(context.Background(), "ok_ID-1", deadChannel()); err != nil {
		t.Errorf("Create of a valid ID: %v", err)
	}
}

// Boot settles the Exports a crash left behind and starts what the store
// enables. Whether recovery runs before the channels start is not observable
// from outside: a started VOD channel does not touch the Export files.
func TestBootRecoversExportsBeforeStartingChannels(t *testing.T) {
	dataDir := t.TempDir()
	const id = "00000000-0000-4000-8000-000000000001"
	dir := filepath.Join(dataDir, "c", "exports")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(export.Job{
		ID: id, ChannelID: "c", State: export.StateRunning, CreatedAt: time.Now(),
		Selection: export.Selection{VideoRep: "v"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, gocfgFor(dataDir))
	t.Cleanup(m.StopAll)
	if err := m.store.Put("c", deadChannel()); err != nil {
		t.Fatal(err)
	}

	m.Boot(context.Background())

	j, ok := m.exports.Get(id)
	if !ok || j.State != export.StateFailed || j.Error == nil || j.Error.Code != export.CodeGatewayRestarted {
		t.Errorf("the interrupted Export = %s %+v, want failed gateway_restarted", j.State, j.Error)
	}
	if m.running("c") == nil {
		t.Error("the enabled channel was not started")
	}
}
