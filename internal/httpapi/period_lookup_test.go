package httpapi

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/gwurl"
	"github.com/a840817a/sluice/internal/store"
)

// Two periods of one channel both hold segment 5 of representation v0, with
// different content: what an origin reset that rewinds the media sequence
// leaves on disk. Each period's segment and init must be reachable, and each
// URL must name exactly one file.
func TestSegmentAndInitURLsNameOnePeriod(t *testing.T) {
	dataDir := t.TempDir()
	const id = "reset"
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	segs, inits := map[string][]byte{}, map[string][]byte{}
	for i, period := range []string{"0", "1"} {
		inits[period] = fmp4Init(uint32(cmafTimescale + i))
		write(store.RepLocation{DataDir: dataDir, ChannelID: id, PeriodID: period, MediaType: "video", ASID: "0", RepID: "v0"}.InitPath(), inits[period])
		segs[period] = fmp4Segment(uint64(i+1) * 1000 * cmafTimescale)
		write(store.RepLocation{DataDir: dataDir, ChannelID: id, PeriodID: period, MediaType: "video", ASID: "0", RepID: "v0"}.SegmentPath(5, store.ExtFMP4), segs[period])
	}

	f := newFixture(t, withDataDir(dataDir), withStoredChannel(id, ch.Config{SourceURL: "http://origin.invalid/a.mpd", Enabled: true, IsVOD: true}))

	for _, period := range []string{"0", "1"} {
		for i := 0; i < 20; i++ {
			code, body := f.get("/v1/channels/" + id + "/segments/" + period + "/v0/5.m4s")
			if code != http.StatusOK || !bytes.Equal(body, segs[period]) {
				t.Fatalf("period %s segment 5: status %d, right file %v", period, code, bytes.Equal(body, segs[period]))
			}
			code, body = f.get("/v1/channels/" + id + "/init/" + period + "/v0.mp4")
			if code != http.StatusOK || !bytes.Equal(body, inits[period]) {
				t.Fatalf("period %s init: status %d, right file %v", period, code, bytes.Equal(body, inits[period]))
			}
		}
	}
	// The period-less URLs could only guess which period was meant.
	for _, path := range []string{"/v1/channels/" + id + "/segments/v0/5.m4s", "/v1/channels/" + id + "/init/v0.mp4"} {
		if code, _ := f.get(path); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
}

// resettingCMAFOrigin serves a live fMP4 stream whose media sequence runs
// 100..104 until reset is set, and then restarts at 0..2 — an encoder restart.
// Segment content encodes which stream and number it is, so a test can tell
// exactly which file a URL returned.
func resettingCMAFOrigin(t *testing.T, reset *atomic.Bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-INDEPENDENT-SEGMENTS\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.42c01e\"\n"+
			"media/v0.m3u8\n")
	})
	mux.HandleFunc("/media/v0.m3u8", func(w http.ResponseWriter, r *http.Request) {
		first, last, stream := 100, 104, "a"
		if reset.Load() {
			first, last, stream = 0, 2, "b"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
		b.WriteString(`#EXT-X-MAP:URI="init.mp4"` + "\n")
		for n := first; n <= last; n++ {
			fmt.Fprintf(&b, "#EXTINF:1.000,\n%s%d.m4s\n", stream, n)
		}
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/media/init.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Write(fmp4Init(cmafTimescale))
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, r *http.Request) {
		w.Write(resetSegment(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/media/"), ".m4s")))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// resetSegment is the content of origin segment name ("a101", "b0", ...).
func resetSegment(name string) []byte {
	n, _ := strconv.Atoi(name[1:])
	base := uint64(n) * cmafTimescale
	if name[0] == 'b' {
		base += 1_000_000 * cmafTimescale
	}
	return fmp4Segment(base)
}

var playlistURI = regexp.MustCompile(`(?m)^http://gw\.test(/\S+)$`)

// An origin reset starts a new period whose numbers rewind below the old
// ones. The live playlist must move on to the new stream after a
// discontinuity, keep media sequence numbers increasing, and every URL it
// lists must return the segment it stands for.
func TestLivePlaylistFollowsOriginReset(t *testing.T) {
	var reset atomic.Bool
	origin := resettingCMAFOrigin(t, &reset)
	f := newFixture(t, withConfig(func(c *config.Config) { c.Worker.FetchWorkers = 2 }))
	f.createChannel("live", ch.Config{
		SourceType: ch.SourceHLS, SourceURL: origin.URL + "/master.m3u8", Enabled: true,
	})
	const mediaPlaylist = "/v1/channels/live/media/v0.m3u8"

	before := f.waitPlaylist(mediaPlaylist, 5)
	beforeSeq := mediaSequence(t, before)
	reset.Store(true)

	var after string
	waitFor(t, "the stream after the reset", func() bool {
		_, body := f.get(mediaPlaylist)
		after = string(body)
		return strings.Count(after, "#EXTINF:") >= 8 && strings.Contains(after, "#EXT-X-DISCONTINUITY\n")
	})
	if seq := mediaSequence(t, after); seq < beforeSeq {
		t.Errorf("media sequence went backwards across the reset: %d then %d", beforeSeq, seq)
	}

	// Walk the playlist in order: stream a 100..104, a discontinuity, then
	// stream b 0..2, each URL returning exactly that segment.
	want := []string{"a100", "a101", "a102", "a103", "a104", "b0", "b1", "b2"}
	var segURIs []string
	for _, m := range playlistURI.FindAllStringSubmatch(after, -1) {
		if !strings.Contains(m[1], "/init/") {
			segURIs = append(segURIs, m[1])
		}
	}
	if len(segURIs) != len(want) {
		t.Fatalf("playlist lists %d segments, want %d:\n%s", len(segURIs), len(want), after)
	}
	for i, uri := range segURIs {
		code, body := f.get(uri)
		if code != http.StatusOK || !bytes.Equal(body, resetSegment(want[i])) {
			t.Errorf("entry %d (%s): status %d, want origin segment %s", i, uri, code, want[i])
		}
	}
	if i := strings.Index(after, "#EXT-X-DISCONTINUITY\n"); i < 0 || !strings.Contains(after[i:], segURIs[5]) || strings.Contains(after[i:], segURIs[4]) {
		t.Errorf("the discontinuity is not between the two streams:\n%s", after)
	}
}

func mediaSequence(t *testing.T, playlist string) int {
	t.Helper()
	m := regexp.MustCompile(`#EXT-X-MEDIA-SEQUENCE:(\d+)`).FindStringSubmatch(playlist)
	if m == nil {
		t.Fatalf("no media sequence in:\n%s", playlist)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// DASH period IDs are arbitrary strings the origin assigns. One that needs encoding must
// still reach its own files through the real router, whichever form of the
// path segment the router hands the handler.
func TestUnusualPeriodIDReachesItsSegment(t *testing.T) {
	dataDir := t.TempDir()
	const id = "odd"
	periods := []string{"p 1", "%", "a$b"}
	want := map[string][]byte{}
	for i, period := range periods {
		want[period] = fmp4Segment(uint64(i+1) * 1000 * cmafTimescale)
		path := store.RepLocation{DataDir: dataDir, ChannelID: id, PeriodID: period, MediaType: "video", ASID: "0", RepID: "v0"}.SegmentPath(5, store.ExtFMP4)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, want[period], 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(path), store.InitFileName), fmp4Init(cmafTimescale), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := newFixture(t, withDataDir(dataDir), withStoredChannel(id, ch.Config{SourceURL: "http://origin.invalid/a.mpd", Enabled: true, IsVOD: true}))
	for _, period := range periods {
		uri := strings.TrimPrefix(gwurl.SegmentURL(f.cfg.Server.BaseURL, id, period, "v0", 5, ".m4s"), f.cfg.Server.BaseURL)
		if code, body := f.get(uri); code != http.StatusOK || !bytes.Equal(body, want[period]) {
			t.Errorf("period %q via %s: status %d, right file %v", period, uri, code, bytes.Equal(body, want[period]))
		}
	}
}
