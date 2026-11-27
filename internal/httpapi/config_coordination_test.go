package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
)

// Pause decoding so VOD completion occurs during an operator's edit request.
// A config read before decoding must not later overwrite the completed mode.
type pausedConfigBody struct {
	reader  io.Reader
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *pausedConfigBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return b.reader.Read(p)
}

func TestConfigEditPreservesVODCompletedDuringRequest(t *testing.T) {
	f := newFixture(t)
	cfg := liveChannel()
	origin := startEmptyLiveHLSOrigin(t)
	cfg.SourceURL = origin.URL + "/master.m3u8"
	f.createChannel("edit", cfg)
	f.waitStatus("edit", "HLS discovery", func(s ch.ChannelStatus) bool {
		return s.Source != nil && s.Source.PollTargets > 0
	})
	started := startedAt(f, "edit")
	cfg.Title = "edited while finishing"
	cfg.FetchHeaders = []ch.Header{{Name: "X-Token", Value: "rotated"}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	body := &pausedConfigBody{reader: bytes.NewReader(data), started: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(body.release) }) }
	defer resume()
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() { response <- f.admin(http.MethodPut, "/admin/api/channels/edit", body) }()
	select {
	case <-body.started:
	case <-time.After(5 * time.Second):
		t.Fatal("edit request did not reach decoding")
	}
	if w := f.admin(http.MethodPost, "/admin/api/channels/edit/transition-to-vod", nil); w.Code != http.StatusAccepted {
		t.Fatalf("transition: %d %s", w.Code, w.Body.String())
	}
	f.waitVODReady("edit")
	resume()
	var w *httptest.ResponseRecorder
	select {
	case w = <-response:
	case <-time.After(5 * time.Second):
		t.Fatal("edit did not complete")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("edit status %d: %s", w.Code, w.Body.String())
	}
	saved, ok := f.store.Get("edit")
	if !ok || !saved.IsVOD || saved.Title != cfg.Title {
		t.Fatalf("edit lost VOD state or operator fields: %+v", saved)
	}
	st := f.status("edit")
	if st.Progress == nil || !st.Progress.StartedAt.Equal(started) || st.Mode != ch.ModeVOD.String() || !f.runningConfig("edit").IsVOD {
		t.Fatal("hot edit replaced or reverted the completed VOD runtime")
	}
	if decodeUpdate(t, w).Restarted {
		t.Fatal("hot edit reported an unnecessary restart")
	}
}

// A directory in place of channels.json forces the atomic rename to fail,
// including when the test runs with permission to write every parent directory.
func failConfigPersistence(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "channels.json")
	backup := filepath.Join(dir, "channels-before-failure.json")
	if err := os.Rename(path, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		if err := os.Rename(backup, path); err != nil {
			t.Error(err)
		}
	})
}

func TestConfigEditPersistenceFailureKeepsCommittedSettings(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "hot edit"
		if restart {
			name = "restart-required edit"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			f := newFixture(t, withDataDir(dir))
			before := liveChannel()
			before.Title = "committed"
			before.FetchHeaders = []ch.Header{{Name: "X-Token", Value: "original"}}
			f.createChannel("edit", before)
			started := startedAt(f, "edit")
			// What Create committed, with the defaults intake filled in.
			committed, _ := f.store.Get("edit")
			failConfigPersistence(t, dir)
			next := before
			next.Title = "must not become visible"
			next.FetchHeaders = []ch.Header{{Name: "X-Token", Value: "must not rotate"}}
			if restart {
				next.SourceURL = "http://127.0.0.1:2/new.m3u8"
			}
			response := f.admin(http.MethodPut, "/admin/api/channels/edit", next)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("failed persistence status=%d: %s", response.Code, response.Body.String())
			}
			saved, ok := f.store.Get("edit")
			if !ok || !reflect.DeepEqual(saved, committed) {
				t.Fatalf("failed edit changed stored settings: %+v", saved)
			}
			if !reflect.DeepEqual(f.runningConfig("edit"), committed) {
				t.Fatal("failed edit did not retain/restore committed runtime settings")
			}
			if !restart && !startedAt(f, "edit").Equal(started) {
				t.Fatal("failed hot edit restarted the channel")
			}
		})
	}
}

// An older request can finish decoding after a newer request has committed.
// Failure must retain that newer commit, never restore the older request's
// snapshot. The HTTP request ordering is deterministic here.
func TestFailedConfigEditDoesNotUndoAnotherCommittedEdit(t *testing.T) {
	dir := t.TempDir()
	f := newFixture(t, withDataDir(dir))
	initial := liveChannel()
	initial.Title = "initial"
	f.createChannel("edit", initial)
	older := initial
	older.Title = "older request that will fail"
	data, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	body := &pausedConfigBody{reader: bytes.NewReader(data), started: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	resume := func() { releaseOnce.Do(func() { close(body.release) }) }
	defer resume()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.admin(http.MethodPut, "/admin/api/channels/edit", body) }()
	select {
	case <-body.started:
	case <-time.After(5 * time.Second):
		t.Fatal("older edit did not reach decoding")
	}
	newer := initial
	newer.Title = "newer successful edit"
	newer.FetchHeaders = []ch.Header{{Name: "X-Token", Value: "newer"}}
	success := f.admin(http.MethodPut, "/admin/api/channels/edit", newer)
	if success.Code != http.StatusOK {
		t.Fatalf("newer edit failed: %s", success.Body.String())
	}
	// What the newer edit committed, with the defaults intake filled in.
	committed, _ := f.store.Get("edit")
	failConfigPersistence(t, dir)
	resume()
	var response *httptest.ResponseRecorder
	select {
	case response = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("older edit did not complete")
	}
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("older edit should fail persistence: %d %s", response.Code, response.Body.String())
	}
	saved, _ := f.store.Get("edit")
	if running := f.runningConfig("edit"); !reflect.DeepEqual(saved, committed) || !reflect.DeepEqual(running, committed) {
		t.Fatalf("failed edit undid newer commit: stored=%+v runtime=%+v", saved, running)
	}
}
