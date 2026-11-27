package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

// An encrypted DASH source cannot be re-signalled as HLS: the master playlist
// refuses it and the health endpoint does not advertise it.
func TestEncryptedDASHIsNotServedAsHLS(t *testing.T) {
	mpd, err := os.ReadFile("../../testdata/manifest.mpd")
	if err != nil {
		t.Skipf("DRM manifest fixture unavailable: %v", err)
	}
	// A VOD restored with the MPD as its origin snapshot.
	dataDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dataDir, "drm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "drm", "origin.mpd"), mpd, 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, withDataDir(dataDir), withStoredChannel("drm", ch.Config{
		SourceURL: "http://127.0.0.1:1/never.mpd", Enabled: true, IsVOD: true,
	}))

	if code, _ := f.get("/v1/channels/drm/master.m3u8"); code != http.StatusNotFound {
		t.Errorf("master.m3u8 for an encrypted DASH source = %d, want 404", code)
	}
	if _, body := f.get("/v1/channels/drm/health"); strings.Contains(string(body), "alt_manifest_url") {
		t.Errorf("health advertises HLS for an encrypted DASH source:\n%s", body)
	}
}

// Before a DASH source's first MPD the channel could become servable as HLS,
// but it has nothing to serve yet, and health must not claim otherwise.
func TestDASHBeforeItsFirstMPDIsNotAdvertisedAsHLS(t *testing.T) {
	// Live, against an origin that never answers.
	f := newFixture(t)
	f.createChannel("early", ch.Config{SourceURL: "http://127.0.0.1:1/never.mpd", Enabled: true})

	if code, _ := f.get("/v1/channels/early/master.m3u8"); code != http.StatusServiceUnavailable {
		t.Errorf("master.m3u8 before the first MPD = %d, want 503", code)
	}
	if _, body := f.get("/v1/channels/early/health"); strings.Contains(string(body), "alt_manifest_url") {
		t.Errorf("health advertises HLS before the first MPD:\n%s", body)
	}
}
