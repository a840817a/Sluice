package httpapi

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// mp4box wraps payload in an ISO-BMFF box header (size + fourcc).
func mp4box(typ string, payload ...[]byte) []byte {
	var body []byte
	for _, p := range payload {
		body = append(body, p...)
	}
	out := make([]byte, 4)
	binary.BigEndian.PutUint32(out, uint32(8+len(body)))
	out = append(out, []byte(typ)...)
	return append(out, body...)
}

// fmp4Init builds a minimal but valid CMAF initialization segment carrying the
// given media timescale — enough for ValidateInit and the mdhd timescale reader.
func fmp4Init(timescale uint32) []byte {
	ts := make([]byte, 4)
	binary.BigEndian.PutUint32(ts, timescale)
	mdhd := []byte{0, 0, 0, 0} // version 0 + flags
	mdhd = append(mdhd, 0, 0, 0, 0, 0, 0, 0, 0)
	mdhd = append(mdhd, ts...)
	mdhd = append(mdhd, 0, 0, 0, 0) // duration
	mdhd = append(mdhd, 0x55, 0xc4) // language "und"
	mdhd = append(mdhd, 0, 0)       // pre_defined
	return mp4box("moov", mp4box("trak", mp4box("mdia", mp4box("mdhd", mdhd))))
}

// fmp4Segment builds a minimal media segment with the given decode time, so it
// passes ValidateSegment (moof + mdat + tfdt) and ReadStartPTS.
func fmp4Segment(baseMediaDecodeTime uint64) []byte {
	bmdt := make([]byte, 8)
	binary.BigEndian.PutUint64(bmdt, baseMediaDecodeTime)
	tfdt := append([]byte{1, 0, 0, 0}, bmdt...) // version 1
	moof := mp4box("moof", mp4box("traf", mp4box("tfdt", tfdt)))
	mdat := mp4box("mdat", []byte{0, 0, 0, 0})
	return append(moof, mdat...)
}

const cmafTimescale = 12800

// startCMAFOrigin serves a fMP4 (CMAF) HLS stream with an EXT-X-MAP init.
func startCMAFOrigin(t *testing.T, segCount int, endList bool) *httptest.Server {
	return startCMAFOriginOpts(t, segCount, endList, -1)
}

// startCMAFOriginOpts additionally emits EXT-X-DISCONTINUITY before the segment
// at discontinuityAt (-1 for none).
func startCMAFOriginOpts(t *testing.T, segCount int, endList bool, discontinuityAt int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-INDEPENDENT-SEGMENTS\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.42c01e,mp4a.40.2\"\n"+
			"media/v0.m3u8\n")
	})
	mux.HandleFunc("/media/v0.m3u8", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n")
		b.WriteString(`#EXT-X-MAP:URI="init.mp4"` + "\n")
		for i := 0; i < segCount; i++ {
			if i == discontinuityAt {
				b.WriteString("#EXT-X-DISCONTINUITY\n")
			}
			fmt.Fprintf(&b, "#EXTINF:4.000,\nseg%d.m4s\n", i)
		}
		if endList {
			b.WriteString("#EXT-X-ENDLIST\n")
		}
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/media/init.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Write(fmp4Init(cmafTimescale))
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/media/seg%d.m4s", &n); err != nil {
			http.NotFound(w, r)
			return
		}
		w.Write(fmp4Segment(uint64(n) * 4 * cmafTimescale))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestCMAFDualOutput is the Phase 4 acceptance test: one CMAF channel serves a
// DASH manifest and an HLS playlist from the very same files on disk.
func TestCMAFDualOutput(t *testing.T) {
	origin := startCMAFOrigin(t, 4, true)
	f := newFixture(t)
	f.createChannel("cmaf", hlsChannelConfig(origin.URL))

	// The source ends with EXT-X-ENDLIST, so wait for the channel to settle into
	// VOD before asserting a static manifest.
	f.waitVODReady("cmaf")
	hls := f.waitPlaylist("/v1/channels/cmaf/media/v0.m3u8", 4)
	if !strings.Contains(hls, "#EXT-X-ENDLIST") {
		t.Fatalf("CMAF channel never reached VOD:\n%s", hls)
	}

	// --- HLS output: fMP4 with an EXT-X-MAP, version 6+ ---
	if !strings.Contains(hls, "#EXT-X-MAP:URI=") {
		t.Errorf("fMP4 HLS playlist must advertise an init map:\n%s", hls)
	}
	if !strings.Contains(hls, "/segments/0/v0/0.m4s") {
		t.Errorf("HLS must reference .m4s segments:\n%s", hls)
	}

	// --- DASH output from the same channel ---
	code, dashBody := f.get("/v1/channels/cmaf/manifest.mpd")
	if code != http.StatusOK {
		t.Fatalf("manifest.mpd for a CMAF channel: got %d, want 200:\n%s", code, dashBody)
	}
	mpd := string(dashBody)
	for _, want := range []string{
		`type="static"`,
		`mimeType="video/mp4"`,
		`codecs="avc1.42c01e,mp4a.40.2"`,
		`<SegmentTimeline>`,
		fmt.Sprintf(`timescale="%d"`, cmafTimescale),
		"v1/channels/cmaf/segments/0/v0/",
		"v1/channels/cmaf/init/0/v0.mp4",
	} {
		if !strings.Contains(mpd, want) {
			t.Errorf("DASH manifest missing %q:\n%s", want, mpd)
		}
	}

	// --- both outputs point at the same files on disk ---
	// DASH uses zero-padded names ($Number%09d$), HLS uses bare numbers; both
	// must resolve to the same stored segment.
	paddedCode, padded := f.get("/v1/channels/cmaf/segments/0/v0/000000000.m4s")
	bareCode, bare := f.get("/v1/channels/cmaf/segments/0/v0/0.m4s")
	if paddedCode != http.StatusOK || bareCode != http.StatusOK {
		t.Fatalf("segment fetch: padded=%d bare=%d", paddedCode, bareCode)
	}
	if !strings.EqualFold(string(padded), string(bare)) {
		t.Error("DASH and HLS segment URLs resolved to different bytes")
	}
	// The shared init segment must serve for both.
	if code, _ := f.get("/v1/channels/cmaf/init/0/v0.mp4"); code != http.StatusOK {
		t.Errorf("init.mp4: got %d, want 200", code)
	}
}

// TestCMAFDiscontinuitySurvivesRestart proves task-23 persistence for fMP4:
// tfdt restores timing on restart, but the discontinuity flag lives only in the
// sidecar. With the origin gone, the restored playlist must still carry it.
func TestCMAFDiscontinuitySurvivesRestart(t *testing.T) {
	origin := startCMAFOriginOpts(t, 4, true, 2) // discontinuity before segment 2

	f := newFixture(t, withStoredChannel("cmaf", hlsChannelConfig(origin.URL)))
	f.waitVODReady("cmaf")
	_, body := f.get("/v1/channels/cmaf/media/v0.m3u8")
	if before := string(body); !strings.Contains(before, "#EXT-X-DISCONTINUITY") {
		t.Fatalf("discontinuity not present before restart:\n%s", before)
	}
	origin.Close()

	// Restart with the origin gone: the discontinuity must be reconstructed
	// from the sidecar, since a .m4s file carries no discontinuity marker.
	f = f.reboot()

	code, body := f.get("/v1/channels/cmaf/media/v0.m3u8")
	if code != http.StatusOK {
		t.Fatalf("playlist after restart: got %d", code)
	}
	after := string(body)
	if n := strings.Count(after, "#EXTINF:"); n != 4 {
		t.Fatalf("after restart %d segments, want 4:\n%s", n, after)
	}
	if !strings.Contains(after, "#EXT-X-DISCONTINUITY") {
		t.Errorf("discontinuity lost across restart (sidecar not consulted for fMP4):\n%s", after)
	}
	// The DASH output must also come back from the same rebuilt index.
	if code, _ := f.get("/v1/channels/cmaf/manifest.mpd"); code != http.StatusOK {
		t.Errorf("manifest.mpd after restart: got %d", code)
	}
}
