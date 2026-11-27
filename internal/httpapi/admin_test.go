package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/store"
)

// decodeUpdate reads the hot-vs-restart outcome the update and restart handlers
// report, so tests assert on the contract the admin UI actually consumes.
func decodeUpdate(t *testing.T, w *httptest.ResponseRecorder) updateResponse {
	t.Helper()
	var got updateResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response %q: %v", w.Body.String(), err)
	}
	return got
}

// liveChannel points at a port nothing listens on, so ingest goroutines really
// run but no origin is contacted. Mirrors channel.deadChannel.
func liveChannel() ch.Config {
	return ch.Config{
		SourceURL:  "http://127.0.0.1:1/index.m3u8",
		SourceType: ch.SourceHLS,
		Enabled:    true,
	}
}

// startedAt waits for channel id to run and returns when it started, which
// changes whenever the channel is restarted.
func startedAt(f *fixture, id string) time.Time {
	f.t.Helper()
	return f.waitStatus(id, "channel "+id+" to run", func(st ch.ChannelStatus) bool {
		return st.Running && st.Progress != nil
	}).Progress.StartedAt
}

func TestHandleUpdateChannel_HotAppliesWithoutRestart(t *testing.T) {
	f := newFixture(t)
	f.createChannel("ch1", liveChannel())
	started := startedAt(f, "ch1")

	body := map[string]interface{}{
		"source_url":            liveChannel().SourceURL, // unchanged
		"source_type":           "hls",
		"title":                 "renamed",
		"playready_license_url": "http://drm.example.com/pr",
		"fetch_headers":         []map[string]string{{"name": "X-Token", "value": "rotated"}},
	}
	w := f.admin(http.MethodPut, "/admin/api/channels/ch1", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	got := decodeUpdate(t, w)
	if got.Restarted {
		t.Errorf("restarted = true for a title/header-only edit, want false (fields: %v)", got.RestartFields)
	}
	if now := f.status("ch1").Progress; now == nil || !now.StartedAt.Equal(started) {
		t.Error("runtime was replaced; the channel was restarted despite a hot-applicable edit")
	}
	if now := f.runningConfig("ch1").Title; now != "renamed" {
		t.Errorf("runtime Title = %q, want %q", now, "renamed")
	}
	stored, _ := f.store.Get("ch1")
	if stored.Title != "renamed" {
		t.Errorf("stored Title = %q, want %q — a hot update must still persist", stored.Title, "renamed")
	}
}

func TestHandleUpdateChannel_RestartsOnFrozenField(t *testing.T) {
	f := newFixture(t)
	f.createChannel("ch1", liveChannel())
	started := startedAt(f, "ch1")

	body := map[string]interface{}{
		"source_url":  "http://127.0.0.1:2/other.m3u8",
		"source_type": "hls",
	}
	w := f.admin(http.MethodPut, "/admin/api/channels/ch1", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	got := decodeUpdate(t, w)
	if !got.Restarted {
		t.Error("restarted = false after changing source_url, want true")
	}
	if len(got.RestartFields) != 1 || got.RestartFields[0] != "source_url" {
		t.Errorf("restart_fields = %v, want [source_url]", got.RestartFields)
	}
	if now := startedAt(f, "ch1"); now.Equal(started) {
		t.Error("runtime unchanged; the channel was not actually restarted")
	}
}

// A channel present in the store but not running must be started by an update,
// not reported as a hot apply against a runtime that does not exist.
func TestHandleUpdateChannel_StartsStoppedChannel(t *testing.T) {
	f := storedFixture(t, "ch1", liveChannel())

	if f.status("ch1").Running {
		t.Fatal("channel should not be running yet")
	}
	body := map[string]interface{}{"source_url": liveChannel().SourceURL, "source_type": "hls", "title": "x"}
	w := f.admin(http.MethodPut, "/admin/api/channels/ch1", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if !f.status("ch1").Running {
		t.Error("channel still not running after update")
	}
	got := decodeUpdate(t, w)
	if !got.Restarted {
		t.Error("restarted = false, want true when the channel had to be started")
	}
	// not_running is an internal sentinel, not a field the operator edited.
	if len(got.RestartFields) != 0 {
		t.Errorf("restart_fields = %v, want empty for a channel that was merely stopped", got.RestartFields)
	}
}

func TestHandleRestartChannel(t *testing.T) {
	f := newFixture(t)
	f.createChannel("ch1", liveChannel())
	started := startedAt(f, "ch1")

	w := f.admin(http.MethodPost, "/admin/api/channels/ch1/restart", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if now := startedAt(f, "ch1"); now.Equal(started) {
		t.Error("runtime unchanged; restart did not take effect")
	}
	if got := decodeUpdate(t, w); !got.Restarted {
		t.Error("restarted = false from the restart endpoint")
	}
}

func TestHandleRestartChannel_NotFound(t *testing.T) {
	f := newFixture(t)
	w := f.admin(http.MethodPost, "/admin/api/channels/nope/restart", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", w.Code)
	}
}

func TestHandleCreateChannel_InvalidChannelID(t *testing.T) {
	f := newFixture(t)
	w := f.admin(http.MethodPost, "/admin/api/channels",
		map[string]interface{}{"id": "bad id!", "source_url": "http://example.com/stream.mpd"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid channel ID, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateChannel_InvalidURLScheme(t *testing.T) {
	f := newFixture(t)
	w := f.admin(http.MethodPost, "/admin/api/channels",
		map[string]interface{}{"id": "testch", "source_url": "file:///etc/passwd"})
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for file:// scheme, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateChannel_EmptyURL(t *testing.T) {
	f := newFixture(t)
	w := f.admin(http.MethodPost, "/admin/api/channels",
		map[string]interface{}{"id": "testch", "source_url": ""})
	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for empty source_url, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateChannel_DuplicateID(t *testing.T) {
	f := storedFixture(t, "dup", ch.Config{SourceURL: "http://example.com/a.mpd", Enabled: true})

	w := f.admin(http.MethodPost, "/admin/api/channels",
		map[string]interface{}{"id": "dup", "source_url": "http://example.com/b.mpd"})
	if w.Code != http.StatusConflict {
		t.Errorf("expected 409 for duplicate channel, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleDeleteChannel_NotFound(t *testing.T) {
	f := newFixture(t)
	w := f.admin(http.MethodDelete, "/admin/api/channels/ghost", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleChannelStatus_NotFound(t *testing.T) {
	f := newFixture(t)
	w := f.admin(http.MethodGet, "/admin/api/channels/ghost/status", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

// An edit to a channel that does not exist is a 404 whatever its body says:
// the channel is looked up before the body is judged.
func TestHandleUpdateChannel_NotFound(t *testing.T) {
	for name, body := range map[string]string{
		"valid config":   `{"source_url":"http://example.com/x.mpd"}`,
		"invalid JSON":   `{`,
		"invalid config": `{"source_url":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			w := f.admin(http.MethodPut, "/admin/api/channels/ghost", strings.NewReader(body))
			if w.Code != http.StatusNotFound {
				t.Errorf("expected 404, got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestHandleUpdateChannel_PreservesInternalVODState(t *testing.T) {
	dataDir := t.TempDir()
	// The origin MPD its VOD transition saved, which a restart reads back.
	mpd, err := os.ReadFile("../../testdata/manifest.mpd")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(filepath.Join(store.ChannelDir(dataDir, "vodch"), "origin.mpd"), mpd); err != nil {
		t.Fatal(err)
	}
	oldCfg := ch.Config{
		SourceURL:           "http://example.com/original.mpd",
		PlayReadyLicenseURL: "http://example.com/pr",
		WidevineLicenseURL:  "http://example.com/wv",
		Enabled:             true,
		IsVOD:               true,
	}
	f := newFixture(t, withDataDir(dataDir), withStoredChannel("vodch", oldCfg))
	if err := f.mgr.Stop("vodch"); err != nil {
		t.Fatal(err)
	}

	body := map[string]interface{}{
		"source_url":            "http://example.com/updated.mpd",
		"playready_license_url": "http://example.com/pr2",
		"widevine_license_url":  "http://example.com/wv2",
		"enable_playready":      false,
		"enable_widevine":       true,
	}
	w := f.admin(http.MethodPut, "/admin/api/channels/vodch", body)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	updated, ok := f.store.Get("vodch")
	if !ok {
		t.Fatal("updated channel missing from store")
	}
	if !updated.IsVOD {
		t.Fatal("expected IsVOD to be preserved on update")
	}
	if updated.PlayReadyEnabled() {
		t.Fatal("expected PlayReady to be disabled")
	}
	if !updated.WidevineEnabled() {
		t.Fatal("expected Widevine to be enabled")
	}
	st := f.status("vodch")
	if !st.Running {
		t.Fatal("expected updated runtime to be running")
	}
	if st.Mode != ch.ModeVOD.String() {
		t.Fatalf("expected runtime to restore as VOD, got %v", st.Mode)
	}
}

// createViaAPI creates channel id through the admin API and fails the test
// unless it answers 201.
func createViaAPI(f *fixture, body map[string]any) {
	f.t.Helper()
	if w := f.admin(http.MethodPost, "/admin/api/channels", body); w.Code != http.StatusCreated {
		f.t.Fatalf("create: status %d, body %s", w.Code, w.Body.String())
	}
}

// Deleting a channel removes it from channels.json but deliberately leaves the
// segments on disk — the handler's own doc says so, and an operator who wanted
// the bytes gone has to say that separately.
func TestAdminDeleteChannelRemovesConfigButNotSegments(t *testing.T) {
	f := newFixture(t)
	createViaAPI(f, map[string]any{
		"id":         "gone",
		"source_url": "http://origin/manifest.mpd",
	})

	// A segment already on disk for that channel.
	segDir := filepath.Join(f.DataDir, "gone")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	segPath := filepath.Join(segDir, "0.m4s")
	if err := os.WriteFile(segPath, []byte("segment"), 0o644); err != nil {
		t.Fatalf("write segment: %v", err)
	}

	w := f.admin(http.MethodDelete, "/admin/api/channels/gone", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d, body %s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); body != "" {
		t.Errorf("204 response carried a body: %q", body)
	}

	if _, ok := f.store.Get("gone"); ok {
		t.Error("channel is still in the store after a 204")
	}
	if _, err := os.Stat(segPath); err != nil {
		t.Errorf("deleting the channel removed its segments from disk: %v", err)
	}
}

// purge=true removes the channel's data as well; a value that is not a bool
// is refused before anything is deleted.
func TestAdminDeleteChannelWithPurgeRemovesItsData(t *testing.T) {
	f := newFixture(t)
	createViaAPI(f, map[string]any{
		"id":         "gone",
		"source_url": "http://origin/manifest.mpd",
	})
	segDir := filepath.Join(f.DataDir, "gone")
	if err := os.MkdirAll(segDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(segDir, "0.m4s"), []byte("segment"), 0o644); err != nil {
		t.Fatalf("write segment: %v", err)
	}

	if w := f.admin(http.MethodDelete, "/admin/api/channels/gone?purge=yes-please", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("bad purge value: status %d, body %s", w.Code, w.Body.String())
	}
	if _, ok := f.store.Get("gone"); !ok {
		t.Fatal("a refused delete removed the channel")
	}

	if w := f.admin(http.MethodDelete, "/admin/api/channels/gone?purge=true", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d, body %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(segDir); !os.IsNotExist(err) {
		t.Errorf("purge left the channel's directory: %v", err)
	}
}

func TestAdminDeleteUnknownChannelIs404(t *testing.T) {
	f := newFixture(t)

	w := f.admin(http.MethodDelete, "/admin/api/channels/nope", nil)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", w.Code, w.Body.String())
	}
}

// A running channel has to be stopped before its config goes away, or its
// ingest goroutines keep writing for a channel nothing can serve.
func TestAdminDeleteStopsARunningChannel(t *testing.T) {
	origin := startClearDASHOrigin(t)
	f := newFixture(t)

	createViaAPI(f, map[string]any{
		"id":         "running",
		"source_url": origin.URL + "/manifest.mpd",
		"enabled":    true,
	})
	if !f.status("running").Running {
		t.Fatal("creating an enabled channel did not start it")
	}

	w := f.admin(http.MethodDelete, "/admin/api/channels/running", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d, body %s", w.Code, w.Body.String())
	}

	if w := f.admin(http.MethodGet, "/admin/api/channels/running/status", nil); w.Code != http.StatusNotFound {
		t.Errorf("status after delete = %d, want 404", w.Code)
	}
	// A runtime left behind would refuse a channel of the same id.
	createViaAPI(f, map[string]any{
		"id":         "running",
		"source_url": origin.URL + "/manifest.mpd",
		"enabled":    true,
	})
}

// The manual transition is the escape hatch for an origin that never signals
// the end of the stream. Its refusals are the operator's feedback, so they must
// arrive with the class of the refusal and a code, not a generic failure.
func TestAdminTransitionToVODUnknownChannelIs404(t *testing.T) {
	f := newFixture(t)

	w := f.admin(http.MethodPost, "/admin/api/channels/idle/transition-to-vod", nil)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body %s)", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, `"code":"channel_not_found"`) {
		t.Errorf("body = %q, want code channel_not_found", body)
	}
}

func TestAdminTransitionToVODAcceptsARunningChannel(t *testing.T) {
	origin := startClearDASHOrigin(t)
	f := newFixture(t)

	createViaAPI(f, map[string]any{
		"id":         "live",
		"source_url": origin.URL + "/manifest.mpd",
		"enabled":    true,
	})

	w := f.admin(http.MethodPost, "/admin/api/channels/live/transition-to-vod", nil)

	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body %s)", w.Code, w.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode body %q: %v", w.Body.String(), err)
	}
	if got["id"] != "live" || got["status"] != "transitioning" {
		t.Errorf("body = %v, want the channel id and a transitioning status", got)
	}
}

// A rejected config names the field at fault and a code the admin UI reads,
// and an edit of an unknown channel is a 404 whatever its body says.
func TestAdminFieldErrorBody(t *testing.T) {
	f := newFixture(t)
	body := func(w *httptest.ResponseRecorder) errorBody {
		t.Helper()
		var got errorBody
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %q: %v", w.Body.String(), err)
		}
		return got
	}

	w := f.admin(http.MethodPost, "/admin/api/channels",
		map[string]any{"id": "bad", "source_url": "file:///etc/passwd"})
	if got := body(w); w.Code != http.StatusBadRequest || got.Field != "source_url" || got.Code != "unsupported_scheme" {
		t.Errorf("create with a file URL = %d %+v, want 400 source_url/unsupported_scheme", w.Code, got)
	}

	f.createChannel("c", liveChannel())
	w = f.admin(http.MethodPut, "/admin/api/channels/c", map[string]any{"source_url": "ftp://example.com/a.m3u8"})
	if got := body(w); w.Code != http.StatusBadRequest || got.Field != "source_url" || got.Code != "unsupported_scheme" {
		t.Errorf("edit with an ftp URL = %d %+v, want 400 source_url/unsupported_scheme", w.Code, got)
	}

	for name, b := range map[string]string{
		"bad scheme":   `{"source_url":"file:///etc/passwd"}`,
		"invalid JSON": `{`,
	} {
		w := f.admin(http.MethodPut, "/admin/api/channels/ghost", strings.NewReader(b))
		if got := body(w); w.Code != http.StatusNotFound || got.Code != "channel_not_found" {
			t.Errorf("edit of an unknown channel with %s = %d %+v, want 404 channel_not_found", name, w.Code, got)
		}
	}
}
