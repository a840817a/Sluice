package httpapi

import (
	"strings"
	"testing"
	"time"
)

// TestHLSLiveRestartResumesWithoutCollapse is a regression test.
//
// An HLS live channel that restarts must seed its per-variant polling state
// from the index (like the DASH watcher seeds lastKnown), otherwise the first
// re-poll re-fetches the whole current window, re-commits segments already on
// disk as duplicate index entries, and the playlist — which requires a strictly
// contiguous run — collapses to a single segment.
func TestHLSLiveRestartResumesWithoutCollapse(t *testing.T) {
	origin := startHLSOrigin(t, 4) // static 4-segment live playlist (no ENDLIST)

	const playlist = "/v1/channels/live1/media/v0.m3u8"
	f := newFixture(t, withStoredChannel("live1", hlsChannelConfig(origin.URL)))
	f.waitPlaylist(playlist, 4)

	f = f.reboot()

	// Let the watcher complete its first re-poll (and any erroneous re-fetch):
	// the playlist must hold four segments throughout.
	stays(t, "the restored playlist to list 4 segments", 2*time.Second, func() bool {
		_, body := f.get(playlist)
		return strings.Count(string(body), "#EXTINF:") == 4
	})

	_, b := f.get(playlist)
	body := string(b)

	if n := strings.Count(body, "#EXTINF:"); n != 4 {
		t.Fatalf("after restart the live playlist has %d segments, want 4 — it either collapsed or duplicated:\n%s", n, body)
	}
	// No segment may appear twice.
	counts := map[string]int{}
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "/v1/channels/live1/segments/") {
			counts[line]++
		}
	}
	if len(counts) != 4 {
		t.Errorf("found %d distinct segment URIs, want 4:\n%s", len(counts), body)
	}
	for uri, n := range counts {
		if n > 1 {
			t.Errorf("segment appears %d times (duplicate) after restart: %s", n, uri)
		}
	}

	// The channel must keep running (a live channel, not terminated).
	if strings.Contains(body, "#EXT-X-ENDLIST") {
		t.Error("live channel came back terminated after restart")
	}
}
