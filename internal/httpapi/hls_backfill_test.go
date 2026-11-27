package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/a840817a/sluice/internal/config"
)

// startFlakyHLSOrigin serves a live 4-segment TS playlist where segment
// flakySeg fails with 503 for the first failCount requests, then succeeds. This
// lets a segment become a genuine hole (retries exhausted) so the poll-driven
// backfill path — not the per-fetch retry — is what must recover it.
func startFlakyHLSOrigin(t *testing.T, flakySeg, failCount int32) *httptest.Server {
	t.Helper()
	var seen int32
	mux := http.NewServeMux()

	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360\nmedia/v0.m3u8\n")
	})
	mux.HandleFunc("/media/v0.m3u8", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
		for i := 0; i < 4; i++ {
			fmt.Fprintf(&b, "#EXTINF:1.000,\nseg%d.ts\n", i)
		}
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/media/seg%d.ts", &n); err != nil {
			http.NotFound(w, r)
			return
		}
		if int32(n) == flakySeg && atomic.AddInt32(&seen, 1) <= failCount {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.Write(tsSegment(n))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestHLSBackfillsInteriorGap proves the gateway re-fetches a segment that was
// lost to a transient failure (a hole below the high-water mark still in the
// origin's window), rather than leaving the playlist permanently short.
func TestHLSBackfillsInteriorGap(t *testing.T) {
	// Segment 2 fails enough times to exhaust its retries and become a hole,
	// then recovers so a later poll can backfill it.
	origin := startFlakyHLSOrigin(t, 2, 2)

	f := newFixture(t, withConfig(func(c *config.Config) { c.Worker.MaxRetriesStatic = 1 }))
	f.createChannel("bf", hlsChannelConfig(origin.URL))

	// The playlist must eventually hold all four contiguous segments. Before the
	// backfill, the hole at 2 collapses the contiguous run — so reaching 4 is
	// proof the gap was filled.
	body := f.waitPlaylist("/v1/channels/bf/media/v0.m3u8", 4)
	if strings.Count(body, "#EXTINF:") != 4 || !strings.Contains(body, "/segments/0/v0/2.ts") {
		t.Fatalf("segment 2 was never backfilled; final playlist:\n%s", body)
	}
}
