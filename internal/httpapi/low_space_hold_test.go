package httpapi

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/store"
)

// Free space the tests report. The gateway's levels are warn 5000 and stop
// 1000, so a hold ends at 2000.
const (
	spaceOK     = 1 << 40
	spaceWarn   = 3000
	spaceLow    = 500  // below stop: held
	spaceMiddle = 1500 // above stop, below twice it: a hold stays
	spaceBack   = 2000 // twice stop: a hold ends
)

// diskSpace is the free space the gateway under test reads.
type diskSpace struct {
	f    *fixture
	free atomic.Uint64
}

func (s *diskSpace) read(string) (uint64, uint64, error) { return s.free.Load(), 1 << 41, nil }

// set makes the gateway read n bytes free now.
func (s *diskSpace) set(n uint64) {
	s.free.Store(n)
	s.f.mgr.RefreshSpace()
}

// holdFixture boots a gateway with the low-space levels above, a download
// queue of 3 tasks, so that a producer of a larger asset really blocks, and a
// fast poll, and takes over the space it reads.
func holdFixture(t *testing.T, opts ...fixtureOption) (*fixture, *diskSpace) {
	t.Helper()
	opts = append([]fixtureOption{withConfig(func(c *config.Config) {
		c.Store.LowSpace = config.LowSpaceConfig{WarnBytes: 5000, StopBytes: 1000}
		c.Worker.QueueSize = 3
		c.Origin.PollInterval = 50 * time.Millisecond
	})}, opts...)
	f := newFixture(t, opts...)
	s := &diskSpace{f: f}
	s.free.Store(spaceOK)
	f.mgr.SetSpaceFunc(s.read)
	return f, s
}

// segGate pauses an origin's segment responses: every one from the pauseAt-th
// on waits until the test opens the gate, so that a test engages the hold
// while a known number of fetches are in flight.
type segGate struct {
	pauseAt int32
	reached chan struct{}
	open    chan struct{}
	once    sync.Once
}

func newSegGate(pauseAt int) *segGate {
	return &segGate{pauseAt: int32(pauseAt), reached: make(chan struct{}), open: make(chan struct{})}
}

// wait is called by the origin for its n-th segment request.
func (g *segGate) wait(n int32) {
	if g == nil || n < g.pauseAt {
		return
	}
	g.once.Do(func() { close(g.reached) })
	<-g.open
}

// movingHLSOrigin serves a media playlist of MPEG-TS segments that the test
// moves: segments 0 to head-1 exist, the playlist lists the last window of
// them (all when window is 0), and it ends with EXT-X-ENDLIST once ended.
type movingHLSOrigin struct {
	srv      *httptest.Server
	head     atomic.Int32
	window   int32
	ended    atomic.Bool
	requests atomic.Int32 // segment requests
	gate     *segGate

	mu        sync.Mutex
	requested map[int]int
}

func startMovingHLSOrigin(t *testing.T, head, window int, ended bool, gate *segGate) *movingHLSOrigin {
	t.Helper()
	o := &movingHLSOrigin{window: int32(window), gate: gate, requested: map[int]int{}}
	o.head.Store(int32(head))
	o.ended.Store(ended)
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n"+
			"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS=\"avc1.4d401e,mp4a.40.2\"\nmedia/v0.m3u8\n")
	})
	mux.HandleFunc("/media/v0.m3u8", func(w http.ResponseWriter, r *http.Request) {
		head := o.head.Load()
		first := int32(0)
		if o.window > 0 && head > o.window {
			first = head - o.window
		}
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
		for i := first; i < head; i++ {
			fmt.Fprintf(&b, "#EXTINF:1.000,\nseg%d.ts\n", i)
		}
		if o.ended.Load() {
			b.WriteString("#EXT-X-ENDLIST\n")
		}
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/media/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/media/seg%d.ts", &n); err != nil || int32(n) >= o.head.Load() {
			http.NotFound(w, r)
			return
		}
		o.gate.wait(o.requests.Add(1))
		o.mu.Lock()
		o.requested[n]++
		o.mu.Unlock()
		w.Header().Set("Content-Type", "video/mp2t")
		w.Write(tsSegment(n))
	})
	o.srv = httptest.NewServer(mux)
	t.Cleanup(o.srv.Close)
	return o
}

// timesRequested is how many times segment n was requested.
func (o *movingHLSOrigin) timesRequested(n int) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.requested[n]
}

// staticDASHOrigin serves a static MPD of segs four-second segments of one
// video and one audio Representation, counting the segment requests.
type staticDASHOrigin struct {
	srv      *httptest.Server
	requests atomic.Int32
}

func startStaticDASHOrigin(t *testing.T, segs int, gate *segGate) *staticDASHOrigin {
	t.Helper()
	o := &staticDASHOrigin{}
	dur := segs * 4
	mpd := fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT%dS">
  <Period id="0" start="PT0S" duration="PT%dS">
    <AdaptationSet mimeType="video/mp4" segmentAlignment="true">
      <Representation id="v0" bandwidth="800000" width="640" height="360" codecs="avc1.4d401e">
        <SegmentTemplate media="v0_$Number%%09d$.m4s" initialization="v0_init.mp4" timescale="90000" duration="360000" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" lang="en" segmentAlignment="true">
      <Representation id="a0" bandwidth="128000" codecs="mp4a.40.2">
        <SegmentTemplate media="a0_$Number%%09d$.m4s" initialization="a0_init.mp4" timescale="90000" duration="360000" startNumber="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, dur, dur)
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dash+xml")
		fmt.Fprint(w, mpd)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasSuffix(name, "_init.mp4") {
			w.Write(fmp4Init(dashTimescale))
			return
		}
		var rep string
		var n int
		if _, err := fmt.Sscanf(name, "%2s_%09d.m4s", &rep, &n); err != nil || n < 1 || n > segs {
			http.NotFound(w, r)
			return
		}
		gate.wait(o.requests.Add(1))
		w.Write(fmp4Segment(uint64(n-1) * dashSegDur))
	})
	o.srv = httptest.NewServer(mux)
	t.Cleanup(o.srv.Close)
	return o
}

// storedMedia reads every media and init file channel id stored, by its path
// under the channel's periods directory. The sidecars are left out: they
// record in the order segments were committed, which a pool of workers does
// not fix.
func storedMedia(t *testing.T, dataDir, id string) map[string]string {
	t.Helper()
	root := filepath.Join(store.ChannelDir(dataDir, id), "periods")
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch filepath.Ext(path) {
		case ".ts", ".m4s", ".mp4":
		default:
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// settled waits until n has not changed for d, and returns it.
func settled(t *testing.T, what string, d time.Duration, n func() int32) int32 {
	t.Helper()
	last, since := n(), time.Now()
	waitFor(t, what+" to settle", func() bool {
		if now := n(); now != last {
			last, since = now, time.Now()
		}
		return time.Since(since) >= d
	})
	return last
}

// A finite asset ingested with the hold engaged part way and released later
// ends with exactly the files the same asset has when nothing held it, and
// becomes VOD only then. Its producer blocks on a queue of 3, so what the
// hold must not do is lose the tasks it had not yet queued.
func TestStaticIngestHeldPartWayStoresTheSameFiles(t *testing.T) {
	const pauseAt = 8
	type origin struct {
		url      string
		requests *atomic.Int32
		total    int32 // segment requests an unheld ingest makes
		config   func(url string) ch.Config
	}
	hlsStatic := func(t *testing.T, gate *segGate) origin {
		o := startMovingHLSOrigin(t, 30, 0, true, gate)
		return origin{o.srv.URL, &o.requests, 30, hlsChannelConfig}
	}
	dashStatic := func(t *testing.T, gate *segGate) origin {
		o := startStaticDASHOrigin(t, 20, gate)
		return origin{o.srv.URL, &o.requests, 40, func(url string) ch.Config {
			return ch.Config{SourceURL: url + "/manifest.mpd", Enabled: true}
		}}
	}
	for name, start := range map[string]func(*testing.T, *segGate) origin{"HLS": hlsStatic, "DASH": dashStatic} {
		t.Run(name, func(t *testing.T) {
			// The same asset with nothing holding it.
			free, _ := holdFixture(t)
			o := start(t, nil)
			free.createChannel("c", o.config(o.url))
			free.waitVODReady("c")
			want := storedMedia(t, free.DataDir, "c")
			if len(want) == 0 {
				t.Fatal("the unheld ingest stored nothing")
			}

			f, space := holdFixture(t)
			gate := newSegGate(pauseAt)
			o = start(t, gate)
			f.createChannel("c", o.config(o.url))
			<-gate.reached
			space.set(spaceLow)
			close(gate.open)

			n := settled(t, "the origin's requests", 400*time.Millisecond, o.requests.Load)
			if n >= o.total {
				t.Fatalf("%d of %d segment requests were made: the hold stopped nothing", n, o.total)
			}
			t.Logf("held after %d of %d segment requests; %d files in the asset", n, o.total, len(want))
			// The producer is blocked on a full queue, not done.
			st := f.waitStatus("c", "the held queue to fill", func(st ch.ChannelStatus) bool {
				return st.Progress != nil && st.Progress.QueueDepth == 3
			})
			if st.IngestHold == nil || st.IngestHold.Reason != "low_disk_space" {
				t.Fatalf("status while held: ingest_hold = %+v", st.IngestHold)
			}
			if st.Mode == ch.ModeVOD.String() {
				t.Fatalf("the channel became VOD while held, with %d of %d segments requested", n, o.total)
			}
			stays(t, "the held ingest to request nothing", 500*time.Millisecond, func() bool { return o.requests.Load() == n })

			space.set(spaceBack)
			f.waitVODReady("c")
			f.waitMode("c", ch.ModeVOD.String())

			got := storedMedia(t, f.DataDir, "c")
			if len(got) != len(want) {
				t.Errorf("held ingest stored %d files, the unheld one %d", len(got), len(want))
			}
			for path, data := range want {
				if g, ok := got[path]; !ok {
					t.Errorf("%s was not stored", path)
				} else if g != data {
					t.Errorf("%s differs from the unheld ingest's", path)
				}
			}
			if st := f.status("c"); st.IngestHold != nil {
				t.Errorf("a VOD still reports ingest_hold %+v", st.IngestHold)
			}
		})
	}
}

// liveDASHOrigin serves a dynamic MPD whose window lists the last window
// segments of those that exist, numbered from 1, and the segments themselves.
// Its SegmentList names each one, so that what is listed does not depend on
// the clock.
type liveDASHOrigin struct {
	srv      *httptest.Server
	head     atomic.Int32 // segments 1 to head exist
	window   int32
	requests atomic.Int32
}

func startLiveDASHOrigin(t *testing.T, head, window int) *liveDASHOrigin {
	t.Helper()
	o := &liveDASHOrigin{window: int32(window)}
	o.head.Store(int32(head))
	ast := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		head := o.head.Load()
		first := max(1, head-o.window+1)
		var urls strings.Builder
		for n := first; n <= head; n++ {
			fmt.Fprintf(&urls, `<SegmentURL media="seg%d.m4s"/>`, n)
		}
		w.Header().Set("Content-Type", "application/dash+xml")
		fmt.Fprintf(w, `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT1S" timeShiftBufferDepth="PT3S" minBufferTime="PT2S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1000000" codecs="avc1.4d401f" width="1280" height="720">
        <SegmentList timescale="90000" duration="180000" startNumber="%d">
          <Initialization sourceURL="init.mp4"/>%s
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, ast, first, urls.String())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/init.mp4" {
			w.Write(fmp4Init(90000))
			return
		}
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/seg%d.m4s", &n); err != nil || n < 1 || int32(n) > o.head.Load() {
			http.NotFound(w, r)
			return
		}
		o.requests.Add(1)
		w.Write(fmp4Segment(uint64(n-1) * 180000))
	})
	o.srv = httptest.NewServer(mux)
	t.Cleanup(o.srv.Close)
	return o
}

// segmentNumbers is the numbers of the video segments channel id stored,
// from the file names under its periods directory.
func segmentNumbers(t *testing.T, dataDir, id string) []int {
	t.Helper()
	var out []int
	for path := range storedMedia(t, dataDir, id) {
		var n int
		if _, err := fmt.Sscanf(filepath.Base(path), "%d", &n); err == nil && filepath.Ext(path) != ".mp4" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// liveHold is what a live channel does across a hold, for either protocol.
// The origin starts with segments 0 to 2 (numbered from 1 for DASH), the
// channel stores them, the hold engages, the origin moves on by three
// segments and then by three more while a window is 3 s long, and the hold
// ends. The segments of the first step have run out of their window by then,
// so the channel stores the last three and not those between, and nothing it
// stores is missing from what it serves.
func liveHold(t *testing.T, f *fixture, space *diskSpace, playlist string, base int, setHead func(head int), requested func() int32) {
	t.Helper()
	f.waitPlaylist(playlist, 3)
	storedBefore := fmt.Sprint(segmentNumbers(t, f.DataDir, "c"))
	before := f.status("c").Progress

	space.set(spaceLow)
	if hold := f.status("c").IngestHold; hold == nil {
		t.Fatal("a live channel below the stop level reports no ingest_hold")
	}
	setHead(6)
	requestsAtHold := settled(t, "the requests", 300*time.Millisecond, requested)
	// The window is 3 s; the hold outlasts it, and what was queued is gone.
	stays(t, "the held channel to fetch and store nothing", 4*time.Second, func() bool {
		return requested() == requestsAtHold && fmt.Sprint(segmentNumbers(t, f.DataDir, "c")) == storedBefore
	})
	setHead(9)
	time.Sleep(300 * time.Millisecond) // a few polls queue the new window
	space.set(spaceBack)

	want := []int{base + 0, base + 1, base + 2, base + 6, base + 7, base + 8}
	waitFor(t, "the segments of the new window to be stored", func() bool {
		return fmt.Sprint(segmentNumbers(t, f.DataDir, "c")) == fmt.Sprint(want)
	})
	// The playlist is the contiguous run that ends at the live edge.
	pl := f.waitPlaylist(playlist, 3)
	t.Logf("playlist after the hold:\n%s", pl)
	if n := strings.Count(pl, "#EXTINF:"); n != 3 || strings.Contains(pl, "#EXT-X-DISCONTINUITY") {
		t.Errorf("playlist has %d segments or a discontinuity, want the 3 of the new window:\n%s", n, pl)
	}
	stays(t, "the stored segments to be the new window and the first", time.Second, func() bool {
		return fmt.Sprint(segmentNumbers(t, f.DataDir, "c")) == fmt.Sprint(want)
	})

	after := f.status("c")
	if after.IngestHold != nil {
		t.Errorf("ingest_hold = %+v after the hold ended", after.IngestHold)
	}
	if after.Progress.SegmentsFailed != before.SegmentsFailed {
		t.Errorf("segments_failed rose from %d to %d across the hold", before.SegmentsFailed, after.Progress.SegmentsFailed)
	}
	t.Logf("segments_dropped %d -> %d across the hold", before.SegmentsDropped, after.Progress.SegmentsDropped)
	for _, line := range strings.Split(pl, "\n") {
		if strings.HasPrefix(line, "http") {
			if code, _ := f.get(strings.TrimPrefix(line, "http://gw.test")); code != http.StatusOK {
				t.Errorf("the playlist lists %s, which answers %d", line, code)
			}
		}
	}
}

// A live HLS channel held while its origin moves past its window stores the
// new window once the hold ends, and serves only what it stored.
func TestLiveHLSIngestHeldPastItsWindow(t *testing.T) {
	f, space := holdFixture(t)
	o := startMovingHLSOrigin(t, 3, 3, false, nil)
	f.createChannel("c", hlsChannelConfig(o.srv.URL))
	liveHold(t, f, space, "/v1/channels/c/media/v0.m3u8", 0, func(h int) { o.head.Store(int32(h)) }, o.requests.Load)
	for n := 3; n <= 5; n++ {
		if got := o.timesRequested(n); got != 0 {
			t.Errorf("segment %d, which left the window during the hold, was requested %d times", n, got)
		}
	}
}

// The same for a live DASH channel. The hold leaves a hole in what is stored
// (1 to 3, then 7 to 9), and a client numbers the segments of the manifest by
// position, so the manifest lists the run at the live edge alone and every
// segment it lists is served.
func TestLiveDASHIngestHeldPastItsWindow(t *testing.T) {
	f, space := holdFixture(t)
	o := startLiveDASHOrigin(t, 3, 3)
	f.createChannel("c", ch.Config{SourceURL: o.srv.URL + "/manifest.mpd", Enabled: true})
	liveHold(t, f, space, "/v1/channels/c/media/v0.m3u8", 1, func(h int) { o.head.Store(int32(h)) }, o.requests.Load)
	code, mpd := f.get("/v1/channels/c/manifest.mpd")
	if code != http.StatusOK {
		t.Fatalf("manifest.mpd: %d", code)
	}
	t.Logf("manifest after the hold:\n%s", mpd)
	if _, periods := summarizeDASH(t, mpd); len(periods) != 1 || periods[0].Segments != 3 {
		t.Errorf("the manifest names %+v, want one period of the 3 segments of the new window:\n%s", periods, mpd)
	}
	media, listed := listedSegments(t, mpd)
	var numbers []uint64
	for _, s := range listed {
		numbers = append(numbers, s.number)
		path := strings.ReplaceAll(media, "$Number%09d$", fmt.Sprintf("%09d", s.number))
		if code, _ := f.get(path); code != http.StatusOK {
			t.Errorf("the manifest lists segment %d, and %s answers %d", s.number, path, code)
		}
	}
	if want := []uint64{7, 8, 9}; !slices.Equal(numbers, want) {
		t.Errorf("the manifest lists segments %v, want %v", numbers, want)
	}
}

// An origin that ends while the hold is on is noticed, and the channel
// becomes VOD only once the hold is over and everything it named is stored.
func TestOriginEndingDuringAHoldBecomesVODAfterIt(t *testing.T) {
	f, space := holdFixture(t)
	o := startMovingHLSOrigin(t, 3, 0, false, nil)
	f.createChannel("c", hlsChannelConfig(o.srv.URL))
	f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 3)

	space.set(spaceLow)
	o.head.Store(6)
	o.ended.Store(true)
	f.waitMode("c", ch.ModeStaticIngesting.String())
	stays(t, "the channel to wait in static_ingesting, held", 1500*time.Millisecond, func() bool {
		st := f.status("c")
		return st.Mode == ch.ModeStaticIngesting.String() && st.IngestHold != nil && len(segmentNumbers(t, f.DataDir, "c")) == 3
	})

	space.set(spaceBack)
	f.waitVODReady("c")
	f.waitMode("c", ch.ModeVOD.String())
	pl := f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 6)
	if !strings.Contains(pl, "#EXT-X-ENDLIST") {
		t.Errorf("the VOD playlist is not ended:\n%s", pl)
	}
}

// A manual transition to VOD is not held: it drains what was queued while the
// disk was low, and the channel is VOD and shows no hold, though the space is
// still below the stop level.
func TestManualVODTransitionCompletesDuringAHold(t *testing.T) {
	f, space := holdFixture(t)
	o := startMovingHLSOrigin(t, 3, 0, false, nil)
	f.createChannel("c", hlsChannelConfig(o.srv.URL))
	f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 3)

	space.set(spaceLow)
	o.head.Store(6)
	f.waitStatus("c", "the held queue to fill", func(st ch.ChannelStatus) bool {
		return st.Progress != nil && st.Progress.QueueDepth == 3
	})
	if n := len(segmentNumbers(t, f.DataDir, "c")); n != 3 {
		t.Fatalf("%d segments stored while held, want 3", n)
	}

	postAdmin(f, "transition-to-vod", http.StatusAccepted)
	f.waitVODReady("c")
	f.waitMode("c", ch.ModeVOD.String())
	if got := len(segmentNumbers(t, f.DataDir, "c")); got != 6 {
		t.Errorf("the VOD stored %d segments, want the 6 the origin had", got)
	}
	if st := f.status("c"); st.IngestHold != nil {
		t.Errorf("a VOD reports ingest_hold %+v", st.IngestHold)
	}
	if got := f.lowSpace().State; got != "held" {
		t.Errorf("low_space.state = %q, want held: the space is still low", got)
	}
}

// Everything a held live channel stored plays: the HLS media playlist and each
// segment and init section it lists, the DASH manifest and each segment it
// lists, numbered the way a client numbers them. A hold stops fetching, not
// serving.
func TestStoredContentPlaysDuringAHold(t *testing.T) {
	f, space := holdFixture(t)
	o := startLiveDASHOrigin(t, 3, 3)
	f.createChannel("c", ch.Config{SourceURL: o.srv.URL + "/manifest.mpd", Enabled: true})
	f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 3)

	space.set(spaceLow)
	st := f.status("c")
	if st.IngestHold == nil || st.Mode != ch.ModeLive.String() {
		t.Fatalf("mode %q, ingest_hold %v: want a live channel that is held", st.Mode, st.IngestHold)
	}

	code, pl := f.get("/v1/channels/c/media/v0.m3u8")
	if code != http.StatusOK {
		t.Fatalf("the media playlist answers %d during a hold", code)
	}
	var hls int
	for _, line := range strings.Split(string(pl), "\n") {
		url := line
		if rest, ok := strings.CutPrefix(line, "#EXT-X-MAP:URI=\""); ok {
			url = strings.TrimSuffix(rest, "\"")
		}
		if !strings.HasPrefix(url, "http") {
			continue
		}
		hls++
		if code, _ := f.get(strings.TrimPrefix(url, "http://gw.test")); code != http.StatusOK {
			t.Errorf("the playlist lists %s, which answers %d during a hold", url, code)
		}
	}
	if hls < 3 {
		t.Fatalf("the playlist lists %d URLs, want at least its 3 segments:\n%s", hls, pl)
	}

	code, mpd := f.get("/v1/channels/c/manifest.mpd")
	if code != http.StatusOK {
		t.Fatalf("the DASH manifest answers %d during a hold", code)
	}
	media, listed := listedSegments(t, mpd)
	if len(listed) < 3 {
		t.Fatalf("the manifest lists %d segments, want at least 3:\n%s", len(listed), mpd)
	}
	for _, s := range listed {
		url := strings.Replace(media, "$Number%09d$", fmt.Sprintf("%09d", s.number), 1)
		if code, _ := f.get(url); code != http.StatusOK {
			t.Errorf("the manifest lists segment %d (%s), which answers %d during a hold", s.number, url, code)
		}
	}
}

// An Export asked for while the disk is low runs to the end while it is still
// low: it writes one bounded file and is not held.
func TestExportRunsToCompletionDuringAHold(t *testing.T) {
	o := startCENCOrigin(t, "clear", nil)
	f, space := holdFixture(t)
	f.createChannel("c", ch.Config{SourceURL: o.srv.URL + "/manifest.mpd", Enabled: true})
	f.waitMode("c", ch.ModeVOD.String())

	space.set(spaceLow)
	if got := f.lowSpace().State; got != "held" {
		t.Fatalf("low_space.state = %q, want held", got)
	}
	p := decode[export.Preflight](t, f.admin(http.MethodPost, "/admin/api/channels/c/exports/preflight", nil))
	w := f.admin(http.MethodPost, "/admin/api/channels/c/exports", p.Default)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create export = %d %s", w.Code, w.Body)
	}
	job := f.waitExport(decode[export.Job](t, w).ID)
	if job.State != export.StateCompleted || job.SizeBytes == 0 {
		t.Fatalf("export ended as %+v, want completed with a file", job)
	}
	if got := f.lowSpace().State; got != "held" {
		t.Errorf("low_space.state = %q after the export, want it held throughout", got)
	}
}

// A channel that decrypts, held from its start, is moved to VOD by hand while
// the disk is still low: the transition converts what was queued and the
// channel becomes VOD.
func TestDecryptingChannelTransitionCompletesDuringAHold(t *testing.T) {
	o := startCENCOrigin(t, "cenc", nil)
	f, space := holdFixture(t, withConfig(func(c *config.Config) { c.Worker.QueueSize = 4096 }))
	space.set(spaceLow)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	f.waitStatus("c", "the held queue to fill", func(st ch.ChannelStatus) bool {
		return st.IngestHold != nil && st.Progress != nil && st.Progress.QueueDepth > 0
	})
	if n := len(segmentNumbers(t, f.DataDir, "c")); n != 0 {
		t.Fatalf("%d segments stored while held before the transition, want none", n)
	}
	queued := settled(t, "the queue", 300*time.Millisecond, func() int32 { return int32(f.status("c").Progress.QueueDepth) })

	postAdmin(f, "transition-to-vod", http.StatusAccepted)
	f.waitVODReady("c")
	f.waitMode("c", ch.ModeVOD.String())
	if n := len(segmentNumbers(t, f.DataDir, "c")); n != int(queued) {
		t.Errorf("the transition stored %d segments, want the %d it had queued", n, queued)
	}
	// A wrong key decrypts without error, so compare with the clear fixture.
	for _, rep := range cencReps {
		assertDecrypted(t, f, o, rep, rep.segments)
	}
	if got := f.lowSpace().State; got != "held" {
		t.Errorf("low_space.state = %q, want held: the space is still low", got)
	}
}

// A channel created, restarted or restored to live while the disk is low is
// held from its first task. Each is told by the hold the gateway already has,
// not pushed to by it.
func TestChannelStartedDuringAHoldIsHeld(t *testing.T) {
	f, space := holdFixture(t)
	space.set(spaceLow)

	t.Run("created", func(t *testing.T) {
		o := startMovingHLSOrigin(t, 4, 0, false, nil)
		f.createChannel("c", hlsChannelConfig(o.srv.URL))
		f.waitStatus("c", "ingest_hold", func(st ch.ChannelStatus) bool { return st.IngestHold != nil })
		stays(t, "a channel created during a hold to fetch nothing", time.Second, func() bool {
			return o.requests.Load() == 0
		})
		space.set(spaceBack)
		f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 4)

		// Restarted while the disk is low again, as its origin moves on.
		space.set(spaceLow)
		o.head.Store(8)
		postAdmin(f, "restart", http.StatusOK)
		f.waitStatus("c", "ingest_hold after the restart", func(st ch.ChannelStatus) bool { return st.Running && st.IngestHold != nil })
		before := o.requests.Load()
		stays(t, "a channel restarted during a hold to fetch nothing", time.Second, func() bool {
			return o.requests.Load() == before
		})
		space.set(spaceBack)
		f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 8)
		if got := o.timesRequested(0); got != 1 {
			t.Errorf("segment 0 was requested %d times: a restart fetches only what it lacks", got)
		}
	})

	t.Run("restored to live", func(t *testing.T) {
		o := startMovingHLSOrigin(t, 3, 0, true, nil)
		f.createChannel("v", hlsChannelConfig(o.srv.URL))
		f.waitVODReady("v")
		space.set(spaceLow)
		if st := f.status("v"); st.IngestHold != nil {
			t.Fatalf("a VOD reports ingest_hold %+v", st.IngestHold)
		}
		if w := f.admin(http.MethodPost, "/admin/api/channels/v/restore-to-live", nil); w.Code != http.StatusOK {
			t.Fatalf("restore-to-live: %d %s", w.Code, w.Body)
		}
		st := f.status("v")
		if st.Mode != ch.ModeLive.String() || st.IngestHold == nil {
			t.Errorf("restored channel: mode %s, ingest_hold %+v, want live and held", st.Mode, st.IngestHold)
		}
	})
}

// Segments a VOD withheld for want of a key are fetched into it whatever the
// free space: it is not ingest.
func TestRefetchIntoVODIsNotHeld(t *testing.T) {
	o, release := rotatingStaticOrigin(t)
	release()
	f, space := holdFixture(t)
	f.createChannel("c", cencChannelConfig(o, cencVideoKey, cencAudioKey))
	f.waitMode("c", ch.ModeVOD.String())

	space.set(spaceLow)
	addKeys(f, cencRotationKey)
	waitRefetchedIntoVOD(f, o)
	if st := f.status("c"); st.IngestHold != nil || st.Mode != ch.ModeVOD.String() {
		t.Errorf("VOD status: mode %s, ingest_hold %+v", st.Mode, st.IngestHold)
	}
}

// A gateway that cannot read the free space never holds, whatever it read
// before.
func TestUnknownSpaceNeverHolds(t *testing.T) {
	f, space := holdFixture(t)
	f.mgr.SetSpaceFunc(func(string) (uint64, uint64, error) { return 0, 0, fmt.Errorf("unsupported") })
	f.mgr.RefreshSpace()
	o := startMovingHLSOrigin(t, 3, 0, false, nil)
	f.createChannel("c", hlsChannelConfig(o.srv.URL))
	f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 3)
	if st := f.status("c"); st.IngestHold != nil {
		t.Errorf("ingest_hold = %+v with the space unknown", st.IngestHold)
	}
	if got := f.lowSpace().State; got != "ok" {
		t.Errorf("low_space.state = %q with the space unknown, want ok", got)
	}

	// A hold already on is kept when the reading fails.
	f.mgr.SetSpaceFunc(space.read)
	space.set(spaceLow)
	f.mgr.SetSpaceFunc(func(string) (uint64, uint64, error) { return 0, 0, fmt.Errorf("unsupported") })
	f.mgr.RefreshSpace()
	if got := f.lowSpace().State; got != "held" {
		t.Errorf("low_space.state = %q after a failed reading, want the hold kept", got)
	}
}

// lowSpace reads the low_space of GET /admin/api/disk.
func (f *fixture) lowSpace() ch.LowSpaceStatus {
	f.t.Helper()
	w := f.admin(http.MethodGet, "/admin/api/disk", nil)
	if w.Code != http.StatusOK {
		f.t.Fatalf("GET /admin/api/disk: %d %s", w.Code, w.Body)
	}
	return decode[struct {
		LowSpace ch.LowSpaceStatus `json:"low_space"`
	}](f.t, w).LowSpace
}

// The JSON of the two additions in each state: exactly these keys, the free
// space read last, and nothing about a hold on a channel that is not held.
func TestLowSpaceJSONShapes(t *testing.T) {
	f, space := holdFixture(t)
	o := startMovingHLSOrigin(t, 3, 0, false, nil)
	f.createChannel("c", hlsChannelConfig(o.srv.URL))
	f.waitPlaylist("/v1/channels/c/media/v0.m3u8", 3)

	keys := func(m map[string]json.RawMessage) string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		return strings.Join(ks, ",")
	}
	lowSpace := func() map[string]json.RawMessage {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(getRaw(t, f.router, "/admin/api/disk")["low_space"], &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	channel := func() map[string]json.RawMessage { return getRaw(t, f.router, "/admin/api/channels/c/status") }
	const (
		base      = "resume_at_bytes,state,stop_bytes,warn_bytes"
		withSince = "resume_at_bytes,since,state,stop_bytes,warn_bytes"
	)

	ls := lowSpace()
	if keys(ls) != base || string(ls["state"]) != `"ok"` || string(ls["warn_bytes"]) != "5000" ||
		string(ls["stop_bytes"]) != "1000" || string(ls["resume_at_bytes"]) != "2000" {
		t.Errorf("ok: low_space = %v", ls)
	}
	if _, ok := channel()["ingest_hold"]; ok {
		t.Error("ok: a channel's status has ingest_hold")
	}

	space.set(spaceWarn)
	ls = lowSpace()
	if keys(ls) != withSince || string(ls["state"]) != `"warn"` {
		t.Errorf("warn: low_space = %v", ls)
	}
	if _, ok := channel()["ingest_hold"]; ok {
		t.Error("warn: a channel's status has ingest_hold")
	}
	if code, _ := f.get("/healthz"); code != http.StatusOK {
		t.Errorf("/healthz = %d while warned", code)
	}

	space.set(spaceLow)
	ls = lowSpace()
	if keys(ls) != withSince || string(ls["state"]) != `"held"` {
		t.Errorf("held: low_space = %v", ls)
	}
	var since time.Time
	if err := json.Unmarshal(ls["since"], &since); err != nil || since.IsZero() {
		t.Errorf("held: since = %s: %v", ls["since"], err)
	}
	st := channel()
	var hold map[string]json.RawMessage
	if err := json.Unmarshal(st["ingest_hold"], &hold); err != nil {
		t.Fatalf("held: ingest_hold = %s: %v", st["ingest_hold"], err)
	}
	if keys(hold) != "free_bytes,reason,resume_at_bytes,since" || string(hold["reason"]) != `"low_disk_space"` ||
		string(hold["free_bytes"]) != "500" || string(hold["resume_at_bytes"]) != "2000" {
		t.Errorf("held: ingest_hold = %v", hold)
	}
	if string(st["mode"]) != `"live"` {
		t.Errorf("held: mode = %s, want it unchanged", st["mode"])
	}
	if _, ok := getRaw(t, f.router, "/admin/api/channels")["c"]; !ok {
		t.Error("the channel list lacks c")
	} else {
		var info struct {
			Status map[string]json.RawMessage `json:"status"`
		}
		if err := json.Unmarshal(getRaw(t, f.router, "/admin/api/channels")["c"], &info); err != nil || info.Status["ingest_hold"] == nil {
			t.Errorf("the channel list leaves out ingest_hold: %v", err)
		}
	}
	if code, body := f.get("/healthz"); code != http.StatusOK {
		t.Errorf("/healthz = %d %s while held", code, body)
	}
	// Nothing an operator does is refused during a hold.
	if w := f.admin(http.MethodPost, "/admin/api/channels/c/restart", nil); w.Code != http.StatusOK {
		t.Errorf("restart during a hold: %d %s", w.Code, w.Body)
	}

	space.set(spaceMiddle)
	if got := lowSpace()["state"]; string(got) != `"held"` {
		t.Errorf("free %d: state = %s, want the hold kept below twice the stop level", spaceMiddle, got)
	}
	space.set(spaceBack)
	ls = lowSpace()
	if string(ls["state"]) != `"warn"` || keys(ls) != withSince {
		t.Errorf("back at twice stop: low_space = %v, want warn", ls)
	}
	space.set(spaceOK)
	if ls = lowSpace(); keys(ls) != base || string(ls["state"]) != `"ok"` {
		t.Errorf("recovered: low_space = %v", ls)
	}
	if _, ok := channel()["ingest_hold"]; ok {
		t.Error("recovered: a channel's status has ingest_hold")
	}
}
