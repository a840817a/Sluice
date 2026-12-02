package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// Exercise the artifact lifecycle through real ingest and a fresh manager.
// Directories at output filenames cause real write failures without depending
// on permissions (which behave differently when tests run as root).
func TestDASHArtifactsSurviveRestartWithOriginOffline(t *testing.T) {
	// A blocked artifact must not stop the channel completing as VOD. A
	// required one is reported as a warning; the optional local export is
	// isolated and reports nothing. Without origin.mpd the VOD is served
	// until the gateway restarts, and comes back VOD failed (ADR-0012).
	for _, name := range []string{"all_outputs", "local.mpd", "origin.mpd", "manifest.mpd"} {
		blocked := name
		if name == "all_outputs" {
			blocked = ""
		}
		t.Run(name, func(t *testing.T) {
			origin := startClearDASHOrigin(t)
			dataDir := t.TempDir()
			const id = "artifacts"
			if blocked != "" {
				if err := os.MkdirAll(filepath.Join(dataDir, id, blocked), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			f := newFixture(t, withDataDir(dataDir),
				withConfig(func(c *config.Config) {
					c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
				}),
				withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
			f.waitVODReady(id)
			status := f.status(id)
			if status.Mode != "vod" {
				t.Fatalf("mode = %q, want vod", status.Mode)
			}
			wantWarning := blocked == "manifest.mpd" || blocked == "origin.mpd"
			if got := len(status.VODWarnings) > 0; got != wantWarning {
				t.Fatalf("vod_warnings = %q, want warning: %v", status.VODWarnings, wantWarning)
			}
			if err := f.mgr.Stop(id); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{"manifest.mpd", "local.mpd", "origin.mpd"} {
				if file == blocked {
					continue
				}
				data, err := os.ReadFile(filepath.Join(dataDir, id, file))
				if err != nil || len(data) == 0 {
					t.Fatalf("artifact %s missing or empty: %v", file, err)
				}
			}
			origin.Close()
			f = f.reboot()
			if blocked == "origin.mpd" {
				if mode := f.status(id).Mode; mode != ch.ModeVODFailed.String() {
					t.Fatalf("mode after a restart without the origin MPD = %v, want VOD failed", mode)
				}
				return
			}
			// A DASH manifest is generated only from the origin MPD the
			// channel restored, so one that names the origin's
			// Representations shows it was.
			code, body := f.get("/v1/channels/" + id + "/manifest.mpd")
			if code != http.StatusOK || !strings.Contains(string(body), `type="static"`) {
				t.Fatalf("manifest after offline restart: %d %s", code, body)
			}
			for _, rep := range []string{`id="v0"`, `id="v1"`} {
				if !strings.Contains(string(body), rep) {
					t.Fatalf("saved origin MPD was not restored: manifest lacks %s:\n%s", rep, body)
				}
			}
			code, body = f.get("/v1/channels/" + id + "/init/0/v0.mp4")
			if code != http.StatusOK || len(body) == 0 {
				t.Fatalf("init unavailable after restart: %d", code)
			}
			for _, file := range []string{"1.m4s", "2.m4s", "3.m4s"} {
				code, body := f.get("/v1/channels/" + id + "/segments/0/v0/" + file)
				if code != http.StatusOK || len(body) == 0 {
					t.Fatalf("segment %s unavailable after restart: %d", file, code)
				}
			}
		})
	}
}

func TestHLSArtifactFailureDoesNotPublishMaster(t *testing.T) {
	origin := startVODHLSOrigin(t, 2)
	dataDir := t.TempDir()
	const id = "hlsartifacts"
	// The second rendition fails after the first has been written. A master
	// must not advertise an incomplete set of media playlists.
	if err := os.MkdirAll(filepath.Join(dataDir, id, "local_1.m3u8"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceType: ch.SourceHLS, SourceURL: origin.URL + "/master.m3u8", Enabled: true}))
	f.waitVODReady(id)
	if data, err := os.ReadFile(filepath.Join(dataDir, id, "local_0.m3u8")); err != nil || len(data) == 0 {
		t.Fatalf("first rendition was not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, id, "local.m3u8")); !os.IsNotExist(err) {
		t.Fatalf("master published despite incomplete media playlists: %v", err)
	}
	if code, body := f.get("/v1/channels/" + id + "/media/v0.m3u8"); code != http.StatusOK || !strings.Contains(string(body), "#EXT-X-ENDLIST") {
		t.Fatalf("optional artifact failure broke serving: %d %s", code, body)
	}
}

// A DASH VOD that restarts without its origin MPD has nothing to describe its
// stored media from, so it comes back VOD failed with a warning naming the
// missing file rather than serving a manifest (ADR-0012). A retry reads the
// files again: it fails the same way while the MPD is still missing, and
// completes once it is back.
func TestRestoredDASHVODWithoutOriginMPDIsVODFailed(t *testing.T) {
	origin := startClearDASHOrigin(t)
	dataDir := t.TempDir()
	const id = "nompd"
	f := newFixture(t, withDataDir(dataDir),
		withConfig(func(c *config.Config) {
			c.Worker = config.WorkerConfig{FetchWorkers: 2, MaxRetriesStatic: 2}
		}),
		withStoredChannel(id, ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true}))
	f.waitVODReady(id)
	if err := f.mgr.Stop(id); err != nil {
		t.Fatal(err)
	}
	origin.Close()

	originMPD := filepath.Join(dataDir, id, "origin.mpd")
	saved, err := os.ReadFile(originMPD)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(originMPD); err != nil {
		t.Fatal(err)
	}
	periodMPDs, err := filepath.Glob(filepath.Join(dataDir, id, "periods", "*", "origin.mpd"))
	if err != nil || len(periodMPDs) == 0 {
		t.Fatalf("no period origin MPDs to remove: %v", err)
	}
	for _, p := range periodMPDs {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}

	f = f.reboot()
	failedForOrigin := func() bool {
		s := f.status(id)
		return s.Mode == "vod_failed" && len(s.VODWarnings) == 1 && strings.Contains(s.VODWarnings[0], "origin.mpd")
	}
	if !failedForOrigin() {
		t.Fatalf("after restart: mode %q, vod_warnings %q; want vod_failed naming origin.mpd", f.status(id).Mode, f.status(id).VODWarnings)
	}
	if code, body := f.get("/v1/channels/" + id + "/manifest.mpd"); code == http.StatusOK {
		t.Fatalf("a VOD failed channel served a manifest:\n%s", body)
	}

	retry := func() {
		t.Helper()
		if w := f.admin(http.MethodPost, "/admin/api/channels/"+id+"/transition-to-vod", nil); w.Code != http.StatusAccepted {
			t.Fatalf("retry refused: %d %s", w.Code, w.Body.String())
		}
	}
	retry()
	waitFor(t, "the retry without the MPD to fail", failedForOrigin)

	if err := os.WriteFile(originMPD, saved, 0o644); err != nil {
		t.Fatal(err)
	}
	retry()
	f.waitMode(id, "vod")
	code, body := f.get("/v1/channels/" + id + "/manifest.mpd")
	if code != http.StatusOK || !strings.Contains(string(body), `type="static"`) {
		t.Fatalf("manifest after a successful retry: %d %s", code, body)
	}
}
