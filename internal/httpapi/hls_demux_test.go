package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// startDemuxedHLSOrigin serves a video variant and a separate (demuxed) audio
// rendition bound to it by an EXT-X-MEDIA audio group.
func startDemuxedHLSOrigin(t *testing.T, segCount int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n"+
			`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="audio.m3u8"`+"\n"+
			`#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401e,mp4a.40.2",AUDIO="aud"`+"\n"+
			"video.m3u8\n")
	})
	media := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := 0; i < segCount; i++ {
				fmt.Fprintf(&b, "#EXTINF:4.000,\n%s%d.ts\n", prefix, i)
			}
			fmt.Fprint(w, b.String())
		}
	}
	mux.HandleFunc("/video.m3u8", media("v"))
	mux.HandleFunc("/audio.m3u8", media("a"))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Serve any v{n}.ts / a{n}.ts with distinct bytes per track+index.
		name := strings.TrimPrefix(r.URL.Path, "/")
		if !strings.HasSuffix(name, ".ts") || len(name) < 4 {
			http.NotFound(w, r)
			return
		}
		var n int
		track := name[0]
		if _, err := fmt.Sscanf(name[1:], "%d.ts", &n); err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		off := 0
		if track == 'a' {
			off = 100
		}
		w.Write(tsSegment(n + off))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestDemuxedHLSAudioIngestedAndServed proves a demuxed HLS source has its
// separate audio rendition ingested into its own AdaptationSet and re-published,
// with the master binding video and audio together.
func TestDemuxedHLSAudioIngestedAndServed(t *testing.T) {
	origin := startDemuxedHLSOrigin(t, 3)

	f := newFixture(t)
	f.createChannel("dx", hlsChannelConfig(origin.URL))

	// Wait for both tracks to publish.
	videoPl := f.waitPlaylist("/v1/channels/dx/media/v0.m3u8", 3)
	audioPl := f.waitPlaylist("/v1/channels/dx/media/a0.m3u8", 3) // the demuxed audio track is ingested and served

	if !strings.Contains(videoPl, "/segments/0/v0/") || !strings.Contains(audioPl, "/segments/0/a0/") {
		t.Error("video and audio playlists must reference their own segments")
	}

	// Master binds the two together.
	_, masterBody := f.get("/v1/channels/dx/master.m3u8")
	master := string(masterBody)
	for _, want := range []string{
		`#EXT-X-MEDIA:TYPE=AUDIO`,
		`GROUP-ID="aud"`,
		`LANGUAGE="en"`,
		"/v1/channels/dx/media/a0.m3u8",
		`AUDIO="aud"`,
		"/v1/channels/dx/media/v0.m3u8",
	} {
		if !strings.Contains(master, want) {
			t.Errorf("master missing %q:\n%s", want, master)
		}
	}

	// Audio segments are served from their own AdaptationSet, distinct from video.
	code, audioSeg := f.get("/v1/channels/dx/segments/0/a0/0.ts")
	if code != http.StatusOK {
		t.Fatalf("audio segment: got %d", code)
	}
	if !bytesEqual(audioSeg, tsSegment(100)) {
		t.Error("audio segment 0 is not the origin audio bytes")
	}
	_, videoSeg := f.get("/v1/channels/dx/segments/0/v0/0.ts")
	if !bytesEqual(videoSeg, tsSegment(0)) {
		t.Error("video segment 0 is not the origin video bytes")
	}
}
