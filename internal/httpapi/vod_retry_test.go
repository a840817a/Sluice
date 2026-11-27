package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

// startEmptyLiveHLSOrigin provides a source that has valid, checkpointable HLS
// discovery state but never completes and never admits segment work.
func startEmptyLiveHLSOrigin(t *testing.T) *httptest.Server {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nmedia.m3u8\n"))
		case "/media.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	return origin
}

func TestAdminVODRetryAfterRebuildFailure(t *testing.T) {
	dir := t.TempDir()
	f := newFixture(t, withDataDir(dir))
	// A reachable, empty live HLS source lets the manual transition checkpoint
	// valid source state without admitting any segment work. The `periods`
	// blocker below is therefore the only reason the first attempt fails.
	origin := startEmptyLiveHLSOrigin(t)
	blocker := filepath.Join(dir, "retry", "periods")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := f.admin(http.MethodPost, "/admin/api/channels", map[string]any{
		"id": "retry", "source_url": origin.URL + "/master.m3u8", "source_type": "hls",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	f.waitStatus("retry", "HLS discovery", func(s ch.ChannelStatus) bool {
		return s.Source != nil && s.Source.PollTargets > 0
	})
	started := startedAt(f, "retry")
	transition := func() {
		t.Helper()
		w := f.admin(http.MethodPost, "/admin/api/channels/retry/transition-to-vod", nil)
		if w.Code != http.StatusAccepted {
			t.Fatalf("transition: %d %s", w.Code, w.Body.String())
		}
	}
	transition()
	f.waitMode("retry", ch.ModeVODFailed.String())
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	transition() // Previously returned HTTP 400 for the stuck transitioning mode.
	f.waitMode("retry", ch.ModeVOD.String())
	if got := startedAt(f, "retry"); !got.Equal(started) {
		t.Fatal("retry replaced the runtime instead of rebuilding the stopped ingest")
	}
}
