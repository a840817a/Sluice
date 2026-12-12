package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/dashdecrypt"
)

// stopFixture is a gateway running a clear DASH channel "c" that reached VOD.
func stopFixture(t *testing.T) *fixture {
	t.Helper()
	origin := startClearDASHOrigin(t)
	f := newFixture(t)
	f.createChannel("c", ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true})
	f.waitVODReady("c")
	f.waitMode("c", ch.ModeVOD.String())
	return f
}

// storedEnabled is what channels.json says about channel id, read from the
// file and not from the manager.
func storedEnabled(t *testing.T, f *fixture, id string) bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.DataDir, "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	c, ok := all[id]
	if !ok {
		t.Fatalf("channels.json has no channel %q", id)
	}
	return c.Enabled
}

// errorCode posts to route of channel id and returns the status and the code
// of the error it answers.
func (f *fixture) errorCode(method, path string) (int, string) {
	f.t.Helper()
	w := f.admin(method, path, nil)
	var body struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body.Code
}

// publicURLs are the endpoints a player uses for the stopped VOD channel.
var publicURLs = []string{
	"/v1/channels/c/manifest.mpd",
	"/v1/channels/c/master.m3u8",
	"/v1/channels/c/init/0/v0.mp4",
	"/v1/channels/c/segments/0/v0/1.m4s",
}

func (f *fixture) assertServed(want int) {
	f.t.Helper()
	for _, u := range publicURLs {
		if code, _ := f.get(u); code != want {
			f.t.Errorf("GET %s = %d, want %d", u, code, want)
		}
	}
}

func hasAction(list []ch.Action, want ch.Action) bool { return slices.Contains(list, want) }

// The whole round trip on a VOD channel: stop takes it offline with its
// media intact and its intent stored, it stays down across a gateway
// restart, an edit does not start it, and the restart action brings it back
// with the same media, for good.
func TestStopAndStartAVODChannel(t *testing.T) {
	f := stopFixture(t)
	f.assertServed(http.StatusOK)
	before := storedMedia(t, f.DataDir, "c")
	if len(before) == 0 {
		t.Fatal("the channel stored no media")
	}
	if st := f.status("c"); st.Stopped || !hasAction(st.Actions, ch.ActionStop) {
		t.Fatalf("a running channel: stopped=%v actions=%v", st.Stopped, st.Actions)
	}

	w := f.admin(http.MethodPost, "/admin/api/channels/c/stop", nil)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"id":"c","status":"stopped"}` {
		t.Fatalf("stop = %d %s", w.Code, w.Body)
	}
	f.assertServed(http.StatusNotFound)
	if got := storedMedia(t, f.DataDir, "c"); !mapsEqual(got, before) {
		t.Error("the stored media changed when the channel stopped")
	}
	if storedEnabled(t, f, "c") {
		t.Error("channels.json still enables the channel")
	}
	st := f.status("c")
	if st.Running || !st.Stopped || hasAction(st.Actions, ch.ActionStop) || !hasAction(st.Actions, ch.ActionRestart) {
		t.Errorf("stopped status: running=%v stopped=%v actions=%v", st.Running, st.Stopped, st.Actions)
	}
	if st.Disk == nil {
		t.Error("a stopped channel's disk usage is not reported")
	}
	if list := decode[map[string]ch.ChannelInfo](t, f.admin(http.MethodGet, "/admin/api/channels", nil)); !list["c"].Status.Stopped {
		t.Error("the listing does not show the stopped channel")
	}
	if code, c := f.errorCode(http.MethodPost, "/admin/api/channels/c/stop"); code != http.StatusConflict || c != "channel_not_running" {
		t.Errorf("second stop = %d %s, want 409 channel_not_running", code, c)
	}

	f = f.reboot()
	f.assertServed(http.StatusNotFound)
	if st := f.status("c"); st.Running || !st.Stopped {
		t.Errorf("after a gateway restart: running=%v stopped=%v", st.Running, st.Stopped)
	}

	// An edit stores the settings and leaves the channel down.
	w = f.admin(http.MethodPut, "/admin/api/channels/c", map[string]any{
		"source_url": startClearDASHOrigin(t).URL + "/manifest.mpd", "title": "edited",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	if got := decode[updateResponse](t, w); got.Restarted {
		t.Errorf("the edit of a stopped channel answered %+v", got)
	}
	f.assertServed(http.StatusNotFound)
	if cfg, _ := f.store.Get("c"); cfg.Title != "edited" || cfg.Enabled || !cfg.IsVOD {
		t.Errorf("stored title=%q enabled=%v is_vod=%v", cfg.Title, cfg.Enabled, cfg.IsVOD)
	}
	if st := f.status("c"); st.Running || !st.Stopped {
		t.Errorf("after the edit: running=%v stopped=%v", st.Running, st.Stopped)
	}

	// Start.
	w = f.admin(http.MethodPost, "/admin/api/channels/c/restart", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("restart = %d %s", w.Code, w.Body)
	}
	f.assertServed(http.StatusOK)
	if got := storedMedia(t, f.DataDir, "c"); !mapsEqual(got, before) {
		t.Error("the stored media changed when the channel started again")
	}
	if !storedEnabled(t, f, "c") {
		t.Error("channels.json does not enable the started channel")
	}
	if st := f.status("c"); !st.Running || st.Stopped || st.Mode != ch.ModeVOD.String() || !hasAction(st.Actions, ch.ActionStop) {
		t.Errorf("started: running=%v stopped=%v mode=%s actions=%v", st.Running, st.Stopped, st.Mode, st.Actions)
	}

	f = f.reboot()
	f.assertServed(http.StatusOK)
	if st := f.status("c"); !st.Running || st.Stopped {
		t.Errorf("after a second gateway restart: running=%v stopped=%v", st.Running, st.Stopped)
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// The stop route is behind the admin login like its siblings.
func TestStopRouteNeedsTheAdminLogin(t *testing.T) {
	f := stopFixture(t)
	w := f.do(httptest.NewRequest(http.MethodPost, "/admin/api/channels/c/stop", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("stop without credentials = %d, want 401", w.Code)
	}
	if st := f.status("c"); !st.Running {
		t.Error("an unauthenticated stop stopped the channel")
	}
}

// A live channel stopped and started ingests again, from the origin's
// current edge, on top of what it stored before.
func TestAStoppedLiveChannelResumesIngest(t *testing.T) {
	f := newFixture(t)
	o := startLiveDASHOrigin(t, 3, 3)
	f.createChannel("c", ch.Config{SourceURL: o.srv.URL + "/manifest.mpd", Enabled: true})
	f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 3)

	if w := f.admin(http.MethodPost, "/admin/api/channels/c/stop", nil); w.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", w.Code, w.Body)
	}
	if code, _ := f.get("/v1/channels/c/manifest.mpd"); code != http.StatusNotFound {
		t.Errorf("a stopped live channel's manifest answers %d", code)
	}
	stored := segmentNumbers(t, f.DataDir, "c")
	requests := o.requests.Load()
	o.head.Store(6)
	stays(t, "the origin not being fetched", 300*time.Millisecond, func() bool { return o.requests.Load() == requests })

	if w := f.admin(http.MethodPost, "/admin/api/channels/c/restart", nil); w.Code != http.StatusOK {
		t.Fatalf("start = %d %s", w.Code, w.Body)
	}
	waitFor(t, "ingest to reach the origin's edge", func() bool {
		return slices.Contains(segmentNumbers(t, f.DataDir, "c"), 6)
	})
	if got := segmentNumbers(t, f.DataDir, "c"); !slices.Equal(got[:len(stored)], stored) {
		t.Errorf("segments before the stop %v are not the first of %v", stored, got)
	}
	if st := f.status("c"); !st.Running || st.Stopped || st.Mode != ch.ModeLive.String() {
		t.Errorf("started: running=%v stopped=%v mode=%s", st.Running, st.Stopped, st.Mode)
	}
}

// Every refusal answers the status and code the scheme gives it.
func TestStopRefusals(t *testing.T) {
	t.Run("unknown channel", func(t *testing.T) {
		f := newFixture(t)
		if code, c := f.errorCode(http.MethodPost, "/admin/api/channels/ghost/stop"); code != http.StatusNotFound || c != "channel_not_found" {
			t.Errorf("stop of an unknown channel = %d %s", code, c)
		}
	})
	t.Run("channel that failed to start", func(t *testing.T) {
		dataDir := t.TempDir()
		for _, dir := range []string{
			filepath.Join(dataDir, "c", "periods", "p0", "audio_1", "a0"),
			filepath.Join(dataDir, "c", dashdecrypt.StagingDirName, "p0", "audio_1.old", "a0"),
		} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		f := newFixture(t, withDataDir(dataDir), withStoredChannel("c", ch.Config{
			SourceURL: "http://127.0.0.1:1/manifest.mpd", KeyMode: ch.KeyModeDecrypt, Enabled: true,
			ContentKeys: []string{"10101010101010101010101010101010:00112233445566778899aabbccddeeff"},
		}))
		st := f.status("c")
		if st.Running || st.Stopped {
			t.Fatalf("a failed start: running=%v stopped=%v, want neither", st.Running, st.Stopped)
		}
		if code, c := f.errorCode(http.MethodPost, "/admin/api/channels/c/stop"); code != http.StatusConflict || c != "channel_not_running" {
			t.Errorf("stop of a channel that never ran = %d %s", code, c)
		}
		if !storedEnabled(t, f, "c") {
			t.Error("a refused stop changed channels.json")
		}
	})
	t.Run("transitioning", func(t *testing.T) {
		f := newFixture(t)
		gate := newSegGate(1) // the in-flight fetch keeps the transition from finishing
		o := startMovingHLSOrigin(t, 3, 0, false, gate)
		t.Cleanup(func() { close(gate.open) }) // before the origin's own Close, which waits for it
		f.createChannel("c", hlsChannelConfig(o.srv.URL))
		<-gate.reached
		postAdmin(f, "transition-to-vod", http.StatusAccepted)
		f.waitMode("c", ch.ModeTransitioning.String())
		if st := f.status("c"); hasAction(st.Actions, ch.ActionStop) {
			t.Errorf("stop is offered while transitioning: %v", st.Actions)
		}
		if code, c := f.errorCode(http.MethodPost, "/admin/api/channels/c/stop"); code != http.StatusConflict || c != "wrong_mode" {
			t.Errorf("stop while transitioning = %d %s, want 409 wrong_mode", code, c)
		}
		if st := f.status("c"); !st.Running || !storedEnabled(t, f, "c") {
			t.Error("a refused stop changed the channel")
		}
	})
}

// An Export in flight refuses a stop with export_active: how the error
// answers, which the manager's own tests pair with the Export itself.
func TestExportActiveAnswersConflict(t *testing.T) {
	w := httptest.NewRecorder()
	writeError(w, ch.ErrExportActive)
	var body struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusConflict || body.Code != "export_active" {
		t.Errorf("export_active answers %d %s", w.Code, w.Body)
	}
}

// What a stopped channel allows, as it did before stopping existed: an
// Export of it is refused, keys stored, the transition refused, restore to
// live starts it, delete removes it.
func TestStoppedChannelOtherOperations(t *testing.T) {
	t.Run("export", func(t *testing.T) {
		f := stopFixture(t)
		postAdmin(f, "stop", http.StatusOK)
		if w := f.admin(http.MethodPost, "/admin/api/channels/c/exports", fullSelection); w.Code != http.StatusConflict ||
			!strings.Contains(w.Body.String(), "export_rejected") {
			t.Errorf("export of a stopped channel = %d %s", w.Code, w.Body)
		}
	})
	t.Run("transition to vod", func(t *testing.T) {
		f := stopFixture(t)
		postAdmin(f, "stop", http.StatusOK)
		if code, c := f.errorCode(http.MethodPost, "/admin/api/channels/c/transition-to-vod"); code != http.StatusConflict || c != "channel_not_running" {
			t.Errorf("transition of a stopped channel = %d %s", code, c)
		}
	})
	t.Run("restore to live", func(t *testing.T) {
		f := stopFixture(t)
		postAdmin(f, "stop", http.StatusOK)
		postAdmin(f, "restore-to-live", http.StatusOK)
		if st := f.status("c"); !st.Running || st.Stopped || !storedEnabled(t, f, "c") {
			t.Errorf("restore to live of a stopped channel: running=%v stopped=%v", st.Running, st.Stopped)
		}
	})
	t.Run("delete", func(t *testing.T) {
		f := stopFixture(t)
		postAdmin(f, "stop", http.StatusOK)
		if w := f.admin(http.MethodDelete, "/admin/api/channels/c", nil); w.Code != http.StatusNoContent {
			t.Errorf("delete of a stopped channel = %d %s", w.Code, w.Body)
		}
	})
}
