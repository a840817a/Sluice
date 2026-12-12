package channel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/export"
)

// storedEnabled is what the store holds for id as Enabled.
func storedEnabled(t *testing.T, m *Manager, id string) bool {
	t.Helper()
	cfg, ok := m.store.Get(id)
	if !ok {
		t.Fatalf("channel %q is not in the store", id)
	}
	return cfg.Enabled
}

func hasAction(actions []Action, want Action) bool {
	for _, a := range actions {
		if a == want {
			return true
		}
	}
	return false
}

// A stop is the operator's intent: the runtime ends and the store says the
// channel is not to run, so it stays down across a gateway restart. The
// channel is still configured, and its status says it was stopped.
func TestStopChannelStoresTheOperatorsIntent(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	if info, _ := m.Channel("c"); info.Status.Stopped || !hasAction(info.Status.Actions, ActionStop) {
		t.Fatalf("a running channel reports stopped=%v actions=%v", info.Status.Stopped, info.Status.Actions)
	}

	if err := m.StopChannel("c"); err != nil {
		t.Fatalf("StopChannel = %v", err)
	}
	if m.running("c") != nil {
		t.Error("the channel still has a runtime")
	}
	if storedEnabled(t, m, "c") {
		t.Error("the store still enables the channel")
	}
	info, ok := m.Channel("c")
	if !ok {
		t.Fatal("a stopped channel must stay listed")
	}
	if info.Status.Running || !info.Status.Stopped {
		t.Errorf("status running=%v stopped=%v, want false, true", info.Status.Running, info.Status.Stopped)
	}
	if hasAction(info.Status.Actions, ActionStop) || !hasAction(info.Status.Actions, ActionRestart) {
		t.Errorf("a stopped channel offers %v, want restart and not stop", info.Status.Actions)
	}
}

// Every refusal leaves the channel exactly as it was.
func TestStopChannelRefusals(t *testing.T) {
	t.Run("unknown channel", func(t *testing.T) {
		m := newTestManager(t, configForTest(t))
		if err := m.StopChannel("nope"); !errors.Is(err, ErrChannelNotFound) {
			t.Fatalf("StopChannel = %v, want ErrChannelNotFound", err)
		}
	})
	t.Run("operator-stopped channel", func(t *testing.T) {
		m := newTestManager(t, configForTest(t))
		t.Cleanup(m.StopAll)
		if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
			t.Fatal(err)
		}
		if err := m.StopChannel("c"); err != nil {
			t.Fatal(err)
		}
		if err := m.StopChannel("c"); !errors.Is(err, ErrChannelNotRunning) {
			t.Fatalf("second StopChannel = %v, want ErrChannelNotRunning", err)
		}
	})
	t.Run("channel that failed to start", func(t *testing.T) {
		m := newTestManager(t, configForTest(t))
		if err := m.store.Put("c", deadChannel()); err != nil {
			t.Fatal(err)
		}
		if err := m.StopChannel("c"); !errors.Is(err, ErrChannelNotRunning) {
			t.Fatalf("StopChannel = %v, want ErrChannelNotRunning", err)
		}
		if !storedEnabled(t, m, "c") {
			t.Error("a refused stop changed the stored intent")
		}
	})
	t.Run("transitioning", func(t *testing.T) {
		m := newTestManager(t, configForTest(t))
		t.Cleanup(m.StopAll)
		rt, err := m.startForTest(context.Background(), "c", deadChannel())
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := rt.modes.Claim(claimManual); !ok {
			t.Fatal("could not put the channel in the VOD transition")
		}
		if info, _ := m.Channel("c"); hasAction(info.Status.Actions, ActionStop) {
			t.Errorf("stop is offered while transitioning: %v", info.Status.Actions)
		}
		if err := m.StopChannel("c"); !errors.Is(err, ErrWrongMode) {
			t.Fatalf("StopChannel = %v, want ErrWrongMode", err)
		}
		if m.running("c") != rt || !storedEnabled(t, m, "c") {
			t.Error("a refused stop changed the channel")
		}
	})
	t.Run("export queued or running", func(t *testing.T) {
		m, _, _ := bigVOD(t, 20)
		g := newGate()
		m.exports.WrapWriter = g.wrap
		t.Cleanup(g.open)
		if _, err := m.StartExport("c", fullSel); err != nil {
			t.Fatal(err)
		}
		<-g.started
		if info, _ := m.Channel("c"); hasAction(info.Status.Actions, ActionStop) {
			t.Errorf("stop is offered during an export: %v", info.Status.Actions)
		}
		within(t, 10*time.Second, "StopChannel", func() {
			if err := m.StopChannel("c"); !errors.Is(err, ErrExportActive) {
				t.Errorf("StopChannel = %v, want ErrExportActive", err)
			}
		})
		if m.running("c") == nil || !storedEnabled(t, m, "c") {
			t.Error("a refused stop changed the channel")
		}
	})
}

// The stop is both or neither: when the store cannot take the new intent
// the channel keeps running and the error comes back.
func TestStopChannelKeepsRunningWhenTheStoreFails(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	rt, err := m.startForTest(context.Background(), "c", deadChannel())
	if err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	good := m.store.path
	m.store.path = blocked // renaming a file over a directory fails

	if err := m.StopChannel("c"); err == nil {
		t.Fatal("StopChannel succeeded although the store could not be written")
	}
	if m.running("c") != rt {
		t.Error("the channel was stopped although its intent could not be stored")
	}
	if !storedEnabled(t, m, "c") {
		t.Error("the store changed although the write failed")
	}
	m.store.path = good
	if err := m.StopChannel("c"); err != nil {
		t.Fatalf("StopChannel once the store works = %v", err)
	}
}

// Start is the restart action: on a stopped channel it starts it and stores
// that the channel is to run, so it comes back at the next boot.
func TestRestartStartsAStoppedChannelAndStoresIt(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	if err := m.StopChannel("c"); err != nil {
		t.Fatal(err)
	}

	if err := m.Restart(context.Background(), "c"); err != nil {
		t.Fatalf("Restart = %v", err)
	}
	if m.running("c") == nil {
		t.Error("restart did not start the stopped channel")
	}
	if !storedEnabled(t, m, "c") {
		t.Error("restart did not store that the channel is to run")
	}
	if info, _ := m.Channel("c"); info.Status.Stopped {
		t.Error("a started channel still reports stopped")
	}
}

// A start that fails still records the operator's intent: the channel is
// enabled, not running, and not "stopped".
func TestRestartRecordsTheIntentWhenTheStartFails(t *testing.T) {
	dataDir := t.TempDir()
	channelDir := filepath.Join(dataDir, "c")
	for _, dir := range []string{
		filepath.Join(channelDir, "periods", "p0", "audio_1", "a0"),
		filepath.Join(channelDir, dashdecrypt.StagingDirName, "p0", "audio_1.old", "a0"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestManager(t, gocfg.Config{Store: gocfg.StoreConfig{DataDir: dataDir}})
	cfg := Config{
		SourceURL: "http://127.0.0.1:1/manifest.mpd", KeyMode: KeyModeDecrypt,
		ContentKeys: []string{"10101010101010101010101010101010:00112233445566778899aabbccddeeff"},
	}
	if err := m.store.Put("c", cfg); err != nil { // Enabled false: the operator stopped it
		t.Fatal(err)
	}

	err := m.Restart(context.Background(), "c")
	if err == nil {
		m.StopAll()
		t.Fatal("the start was meant to fail")
	}
	if m.running("c") != nil {
		t.Error("the channel runs although its start failed")
	}
	if !storedEnabled(t, m, "c") {
		t.Error("the failed start lost the operator's intent to run the channel")
	}
	info, _ := m.Channel("c")
	if info.Status.Running || info.Status.Stopped {
		t.Errorf("status running=%v stopped=%v, want a channel that is neither", info.Status.Running, info.Status.Stopped)
	}
}

// A restart of a channel that is running leaves what is stored alone.
func TestRestartOfARunningChannelStaysEnabled(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	rt, err := m.startForTest(context.Background(), "c", deadChannel())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Restart(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if m.running("c") == nil || m.running("c") == rt || !storedEnabled(t, m, "c") {
		t.Error("restart of a running channel did not give a new running, enabled channel")
	}
}

// An edit of a stopped channel stores the new settings and starts nothing.
func TestUpdateConfigOfAStoppedChannelKeepsItStopped(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	if err := m.StopChannel("c"); err != nil {
		t.Fatal(err)
	}

	next := deadChannel()
	next.Title = "edited"
	res, err := m.UpdateConfig(context.Background(), "c", next)
	if err != nil {
		t.Fatalf("UpdateConfig = %v", err)
	}
	if res.Restarted || len(res.RestartFields) != 0 {
		t.Errorf("result %+v claims a restart", res)
	}
	if m.running("c") != nil {
		t.Error("an edit started the stopped channel")
	}
	cfg, _ := m.store.Get("c")
	if cfg.Enabled || cfg.Title != "edited" {
		t.Errorf("stored enabled=%v title=%q, want false, edited", cfg.Enabled, cfg.Title)
	}
	if info, _ := m.Channel("c"); !info.Status.Stopped {
		t.Error("the edited channel is no longer reported stopped")
	}
}

// An invalid edit of a stopped channel is refused like any other.
func TestUpdateConfigOfAStoppedChannelValidates(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	if err := m.StopChannel("c"); err != nil {
		t.Fatal(err)
	}
	bad := deadChannel()
	bad.SourceURL = "not a url"
	if _, err := m.UpdateConfig(context.Background(), "c", bad); err == nil {
		t.Fatal("an invalid edit of a stopped channel was accepted")
	}
	if cfg, _ := m.store.Get("c"); cfg.SourceURL == "not a url" {
		t.Error("the invalid edit was stored")
	}
}

// A channel that is not running but enabled (its start failed) is still
// started by an edit, as it always was.
func TestUpdateConfigStartsAnEnabledChannelThatIsNotRunning(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	if err := m.store.Put("c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	next := deadChannel()
	next.Title = "edited"
	res, err := m.UpdateConfig(context.Background(), "c", next)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Restarted || m.running("c") == nil || !storedEnabled(t, m, "c") {
		t.Errorf("result %+v, running=%v: an edit must start an enabled channel", res, m.running("c") != nil)
	}
}

// An edit of a running channel is applied in place and leaves it enabled.
func TestUpdateConfigOfARunningChannelIsUnchanged(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	rt, err := m.startForTest(context.Background(), "c", deadChannel())
	if err != nil {
		t.Fatal(err)
	}
	next := deadChannel()
	next.Title = "edited"
	res, err := m.UpdateConfig(context.Background(), "c", next)
	if err != nil {
		t.Fatal(err)
	}
	if res.Restarted || m.running("c") != rt || !storedEnabled(t, m, "c") || rt.Config().Title != "edited" {
		t.Errorf("result %+v: a running channel's edit must be hot-applied and keep it enabled", res)
	}
}

// The boot filter, through the real restart path: a second manager over the
// same store file starts what is enabled and leaves a stopped channel down.
func TestBootKeepsAStoppedChannelStopped(t *testing.T) {
	gw := configForTest(t)
	path := filepath.Join(gw.Store.DataDir, "channels.json")
	first, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	m1 := NewManager(gw, first)
	for _, id := range []string{"on", "off"} {
		if _, err := m1.startForTest(context.Background(), id, deadChannel()); err != nil {
			t.Fatal(err)
		}
	}
	if err := m1.StopChannel("off"); err != nil {
		t.Fatal(err)
	}
	m1.StopAll()

	second, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	m2 := NewManager(gw, second)
	t.Cleanup(m2.StopAll)
	m2.Boot(context.Background())

	if m2.running("on") == nil {
		t.Error("the enabled channel did not come back")
	}
	if m2.running("off") != nil {
		t.Error("the stopped channel came back at boot")
	}
	info, ok := m2.Channel("off")
	if !ok || !info.Status.Stopped {
		t.Errorf("after boot the stopped channel is listed=%v stopped=%v", ok, info.Status.Stopped)
	}
}

// StopChannel joins the runtime's goroutines as Stop does: a key fetch that
// outlives the channel's context would still be running here.
func TestStopChannelCancelsInFlightKeyFetch(t *testing.T) {
	keyHit := make(chan struct{})
	keyCancelled := make(chan struct{}, 1)
	origin := startHangingKeyHLSOrigin(t, 10, keyHit, keyCancelled)

	m := newTestManager(t, gocfg.Config{
		Server: gocfg.ServerConfig{BaseURL: "http://gw.test"},
		Store:  gocfg.StoreConfig{DataDir: t.TempDir()},
		Worker: gocfg.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 1},
		Window: gocfg.WindowConfig{Depth: time.Hour},
	})
	t.Cleanup(m.StopAll)
	if _, err := m.startForTest(context.Background(), "ch1", Config{
		SourceType: SourceHLS, SourceURL: origin.URL + "/master.m3u8",
		KeyMode: KeyModePassthrough, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-keyHit:
	case <-time.After(15 * time.Second):
		t.Fatal("the gateway never requested the content key")
	}
	if err := m.StopChannel("ch1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-keyCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the key fetch was still running 3s after StopChannel returned")
	}
}

// While StopChannel waits for the runtime's goroutines it holds neither the
// manager lock nor, for other channels, anything else: handlers keep
// answering and another channel starts.
func TestStopChannelWaitsWithoutHoldingTheManagerLock(t *testing.T) {
	base := deadChannel()
	m, _, rt := managerForConfigUpdate(t, "a", base)

	stopping := make(chan struct{})
	cancel := rt.cancel
	var once sync.Once
	rt.cancel = func() { cancel(); once.Do(func() { close(stopping) }) }
	rt.wg.Add(1) // a goroutine that has not finished
	var release sync.Once
	done := func() { release.Do(rt.wg.Done) }
	defer done()
	result := make(chan error, 1)
	go func() { result <- m.StopChannel("a") }()
	select {
	case <-stopping:
	case <-time.After(5 * time.Second):
		t.Fatal("StopChannel did not cancel the runtime")
	}

	within(t, 5*time.Second, "handlers while StopChannel waits", func() {
		if m.Get("a") != nil {
			t.Error("the runtime is still served while it winds down")
		}
		if _, ok := m.Channel("a"); !ok {
			t.Error("the channel vanished from the listing")
		}
		if _, err := m.startForTest(context.Background(), "b", base); err != nil {
			t.Errorf("start of another channel: %v", err)
		}
	})
	select {
	case err := <-result:
		t.Fatalf("StopChannel returned (%v) before the runtime's goroutines finished", err)
	case <-time.After(100 * time.Millisecond):
	}
	done()
	if err := <-result; err != nil {
		t.Fatalf("StopChannel = %v", err)
	}
}

// Whatever order a stop and the other operations interleave in, the channel
// ends consistent: it runs exactly when the store says it is enabled, and an
// operation that lost the race got a refusal, not a corrupt state.
func TestStopChannelRacesLeaveAConsistentChannel(t *testing.T) {
	refusal := func(err error) bool {
		return err == nil || errors.Is(err, ErrChannelNotRunning) || errors.Is(err, ErrWrongMode) ||
			errors.Is(err, ErrChannelNotFound) || errors.Is(err, ErrExportActive)
	}
	ops := map[string]func(m *Manager) error{
		"stop":    func(m *Manager) error { return m.StopChannel("c") },
		"restart": func(m *Manager) error { return m.Restart(context.Background(), "c") },
		"edit": func(m *Manager) error {
			next := deadChannel()
			next.Title = fmt.Sprint(time.Now().UnixNano())
			_, err := m.UpdateConfig(context.Background(), "c", next)
			return err
		},
		"vod":     func(m *Manager) error { return m.TransitionToVOD("c") },
		"restore": func(m *Manager) error { return m.RestoreToLive(context.Background(), "c") },
		"export": func(m *Manager) error {
			_, err := m.StartExport("c", fullSel)
			return err
		},
	}
	for round := 0; round < 6; round++ {
		m := newTestManager(t, configForTest(t))
		if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for rep := 0; rep < 2; rep++ {
			for name, op := range ops {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := op(m); !refusal(err) {
						var rej *export.RejectedError
						if !errors.As(err, &rej) {
							t.Errorf("%s: %v", name, err)
						}
					}
				}()
			}
		}
		within(t, 60*time.Second, "the racing operations", wg.Wait)
		cfg, ok := m.store.Get("c")
		if !ok {
			t.Fatal("the channel left the store")
		}
		if got := m.running("c") != nil; got != cfg.Enabled {
			t.Errorf("round %d: running=%v but stored enabled=%v", round, got, cfg.Enabled)
		}
		m.StopAll()
	}
}

// A stop racing a delete: one wins, the other is refused or finds nothing.
func TestStopChannelRacesDelete(t *testing.T) {
	for round := 0; round < 6; round++ {
		m := newTestManager(t, configForTest(t))
		if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
			t.Fatal(err)
		}
		var stopErr, delErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); stopErr = m.StopChannel("c") }()
		go func() { defer wg.Done(); delErr = m.Delete("c", DeleteOptions{}) }()
		within(t, 60*time.Second, "stop and delete", wg.Wait)
		if delErr != nil {
			t.Fatalf("Delete = %v", delErr)
		}
		if stopErr != nil && !errors.Is(stopErr, ErrChannelNotFound) {
			t.Errorf("StopChannel lost to Delete with %v, want ErrChannelNotFound", stopErr)
		}
		if _, ok := m.store.Get("c"); ok || m.running("c") != nil {
			t.Errorf("round %d: the deleted channel is still stored or running", round)
		}
		m.StopAll()
	}
}

// Of several simultaneous stops exactly one succeeds; the rest are refused.
func TestSimultaneousStopsHaveOneWinner(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	if _, err := m.startForTest(context.Background(), "c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- m.StopChannel("c") }()
	}
	within(t, 30*time.Second, "the stops", wg.Wait)
	close(errs)
	won := 0
	for err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, ErrChannelNotRunning):
			t.Errorf("a losing stop got %v, want ErrChannelNotRunning", err)
		}
	}
	if won != 1 {
		t.Errorf("%d stops succeeded, want exactly 1", won)
	}
}

// The stop action is offered for a running channel that no Export, and no
// transition, refuses, and never for one that is not running.
func TestAllowedActionsOfferStop(t *testing.T) {
	on, off := deadChannel(), deadChannel()
	off.Enabled = false
	rt := completeRuntime(t, "c", on)
	if !hasAction(allowedActions(on, rt, false), ActionStop) {
		t.Error("stop is not offered for a running channel")
	}
	if hasAction(allowedActions(on, rt, true), ActionStop) {
		t.Error("stop is offered while an export is busy")
	}
	if hasAction(allowedActions(off, nil, false), ActionStop) || hasAction(allowedActions(on, nil, false), ActionStop) {
		t.Error("stop is offered for a channel that is not running")
	}
	if !hasAction(allowedActions(off, nil, false), ActionRestart) {
		t.Error("a stopped channel must keep the action that starts it")
	}
	rt.modes.Claim(claimManual)
	if hasAction(allowedActions(on, rt, false), ActionStop) {
		t.Error("stop is offered while transitioning")
	}
}
