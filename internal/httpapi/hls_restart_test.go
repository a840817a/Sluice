package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestHLSVODSurvivesRestartWithOriginOffline is the Phase 3 acceptance test.
//
// A finished HLS stream is ingested, the gateway restarts, and the origin is
// gone. Everything served afterwards must come from disk: the segment files
// plus the per-representation metadata sidecar, since MPEG-TS carries no timing
// of its own.
func TestHLSVODSurvivesRestartWithOriginOffline(t *testing.T) {
	origin := startHLSVODOrigin(t, 4)

	// --- first boot: ingest the whole stream ---
	f := newFixture(t, withStoredChannel("vod1", hlsChannelConfig(origin.URL)))

	// Wait for the channel to finish and settle into VOD.
	f.waitVODReady("vod1")
	before := f.waitPlaylist("/v1/channels/vod1/media/v0.m3u8", 4)
	if !strings.Contains(before, "#EXT-X-ENDLIST") {
		t.Fatalf("channel never reached VOD before restart:\n%s", before)
	}
	// VOD state must have been persisted for the restart to restore it.
	if cfg, ok := f.store.Get("vod1"); !ok || !cfg.IsVOD {
		t.Fatalf("IsVOD not persisted for the HLS channel: %+v", cfg)
	}

	// --- the origin disappears ---
	origin.Close()

	// --- second boot: everything must come from disk ---
	f = f.reboot()

	code, body := f.get("/v1/channels/vod1/media/v0.m3u8")
	after := string(body)
	if code != http.StatusOK {
		t.Fatalf("playlist after restart: got %d:\n%s", code, after)
	}
	if n := strings.Count(after, "#EXTINF:"); n != 4 {
		t.Fatalf("after restart %d segments, want 4 — the DVR window was lost:\n%s", n, after)
	}
	if !strings.Contains(after, "#EXT-X-ENDLIST") {
		t.Errorf("restored VOD playlist is not terminated:\n%s", after)
	}
	// Durations must be restored, not guessed.
	if !strings.Contains(after, "#EXTINF:4.000000,") {
		t.Errorf("segment durations not restored from the sidecar:\n%s", after)
	}
	if strings.Contains(after, "#EXT-X-TARGETDURATION:0") {
		t.Errorf("restored playlist advertises a zero target duration:\n%s", after)
	}

	// Segments must still be servable, byte for byte.
	for n := 0; n < 4; n++ {
		code, got := f.get(fmt.Sprintf("/v1/channels/vod1/segments/0/v0/%d.ts", n))
		if code != http.StatusOK {
			t.Fatalf("segment %d.ts after restart: got %d", n, code)
		}
		if string(got) != string(tsSegment(n)) {
			t.Errorf("segment %d.ts corrupted across restart", n)
		}
	}
}

// TestHLSLiveDVRSurvivesRestart covers the live case: the channel keeps
// ingesting after a restart, but the history recorded before it is still there.
func TestHLSLiveDVRSurvivesRestart(t *testing.T) {
	origin := startHLSOrigin(t, 4) // live: no EXT-X-ENDLIST

	f := newFixture(t, withStoredChannel("live1", hlsChannelConfig(origin.URL)))
	f.waitPlaylist("/v1/channels/live1/media/v0.m3u8", 4)

	f = f.reboot()

	// The pre-restart segments must be present immediately, without waiting for
	// them to be re-fetched.
	code, body := f.get("/v1/channels/live1/media/v0.m3u8")
	after := string(body)
	if code != http.StatusOK {
		t.Fatalf("playlist after restart: got %d", code)
	}
	if n := strings.Count(after, "#EXTINF:"); n < 4 {
		t.Errorf("after restart %d segments, want at least the 4 recorded before:\n%s", n, after)
	}
	// A live channel must not come back terminated.
	if strings.Contains(after, "#EXT-X-ENDLIST") {
		t.Errorf("live channel restored as ended:\n%s", after)
	}
}
