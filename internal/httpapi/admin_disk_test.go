package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// writeFile creates dir/rel with n bytes.
func writeFile(t *testing.T, dir, rel string, n int) {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

// getRaw answers an admin GET with its body decoded into generic JSON.
func getRaw(t *testing.T, h http.Handler, path string) map[string]json.RawMessage {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.SetBasicAuth(testAdminUser, testAdminPass)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET %s: %v: %s", path, err, w.Body)
	}
	return out
}

// A channel's status has no disk until a walk of its directory has finished,
// and has it after, whether or not the channel runs. The disk endpoint adds
// up the walked directories and lists those that are no channel's.
func TestDiskStatusAndEndpoint(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{
		Server: config.ServerConfig{BaseURL: "http://gw.test"},
		Store:  config.StoreConfig{DataDir: dir},
		Admin:  config.AdminConfig{Username: testAdminUser, Password: testAdminPass},
		Worker: config.WorkerConfig{FetchWorkers: 1},
	}
	writeFile(t, dir, "c1/periods/p/seg", 100)
	writeFile(t, dir, "c1/exports/e.mp4", 25)
	writeFile(t, dir, "old/exports/e.mp4", 30)
	writeFile(t, dir, "old/periods/p/seg", 4)
	st, err := ch.NewStore(filepath.Join(dir, "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put("c1", ch.Config{SourceURL: "http://127.0.0.1:1/m.mpd"}); err != nil {
		t.Fatal(err)
	}
	mgr := ch.NewManager(cfg, st)

	// Nothing is walked until Boot starts the tracker, so the state before
	// any walk can be looked at.
	mgr.SetSpaceFunc(func(string) (uint64, uint64, error) { return 7000, 9000, nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := NewRouter(cfg, NewServer(cfg, mgr), NewAdminServer(ctx, mgr), UI{})

	if _, ok := getRaw(t, h, "/admin/api/channels/c1/status")["disk"]; ok {
		t.Error("status has disk before the first walk")
	}
	if _, ok := getRaw(t, h, "/admin/api/channels")["c1"]; !ok {
		t.Fatal("the channel list lacks c1")
	}
	before := getRaw(t, h, "/admin/api/disk")
	if string(before["used_bytes"]) != "0" || string(before["leftovers"]) != "[]" {
		t.Errorf("disk before the first walk: %v", before)
	}

	mgr.Boot(ctx)
	t.Cleanup(mgr.StopAll)
	waitFor(t, "the first walk", func() bool {
		_, ok := getRaw(t, h, "/admin/api/channels/c1/status")["disk"]
		return ok
	})
	var status ch.ChannelStatus
	raw, _ := json.Marshal(getRaw(t, h, "/admin/api/channels/c1/status"))
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.Running || status.Disk == nil || *status.Disk != (ch.DiskStats{DataBytes: 100, ExportBytes: 25}) {
		t.Errorf("status of the stopped channel: running %v disk %+v, want 100/25", status.Running, status.Disk)
	}

	got := getRaw(t, h, "/admin/api/disk")
	want := map[string]string{
		"free_bytes": "7000", "total_bytes": "9000", "used_bytes": "159",
		"leftovers":       `[{"name":"old","data_bytes":4,"export_bytes":30}]`,
		"low_space":       `{"state":"ok","warn_bytes":0,"stop_bytes":0,"resume_at_bytes":0}`,
		"history_default": `{"history":"all","history_max_age":"","history_max_bytes":""}`,
		"cleanup":         `"disabled"`,
	}
	for k, v := range want {
		if string(got[k]) != v {
			t.Errorf("%s = %s, want %s", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("disk answer has keys %v, want %d of them", got, len(want))
	}
}

// With the space unknown the answer leaves free and total out, and with no
// leftovers it says so with an empty list. With no low-space levels set it is
// ok, with both levels off.
func TestDiskEndpointWithUnknownSpace(t *testing.T) {
	f := newFixture(t)
	f.mgr.SetSpaceFunc(func(string) (uint64, uint64, error) { return 0, 0, errors.New("unsupported") })

	w := f.admin(http.MethodGet, "/admin/api/disk", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/disk: %d %s", w.Code, w.Body)
	}
	body := strings.TrimSpace(w.Body.String())
	if want := `{"used_bytes":0,"leftovers":[],"low_space":{"state":"ok","warn_bytes":0,"stop_bytes":0,"resume_at_bytes":0},"history_default":{"history":"all","history_max_age":"","history_max_bytes":""},"cleanup":"disabled"}`; body != want {
		t.Errorf("answer = %s, want %s", body, want)
	}
}

// The answer says what store.cleanup is, which decides whether a channel under
// history window deletes: the UI asks before a save or a restore that would.
func TestDiskEndpointReportsCleanup(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []fixtureOption
		want string
	}{
		{"unset reads as disabled", nil, `"disabled"`},
		{"disabled", []fixtureOption{withConfig(func(c *config.Config) { c.Store.Cleanup = config.CleanupDisabled })}, `"disabled"`},
		{"on_expire", []fixtureOption{withConfig(func(c *config.Config) { c.Store.Cleanup = config.CleanupOnExpire })}, `"on_expire"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.opts...)
			w := f.admin(http.MethodGet, "/admin/api/disk", nil)
			if w.Code != http.StatusOK {
				t.Fatalf("GET /admin/api/disk: %d %s", w.Code, w.Body)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if string(got["cleanup"]) != tc.want {
				t.Errorf("cleanup = %s, want %s", got["cleanup"], tc.want)
			}
		})
	}
}
