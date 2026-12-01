package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// A live origin addressed by a SegmentTimeline whose one S repeats without
// end, whose availabilityStartTime is a minute past and whose window is six
// seconds, has its segments fetched at the live edge, by the number and
// time the S places there, not those of the first window it ever had, and
// none before it ends: the origin answers 404 for a segment still in
// progress.
func TestDASHOpenEndedTimelineFetchesTheLiveEdge(t *testing.T) {
	const base = 900000 // S@t and presentationTimeOffset
	ast := time.Now().Add(-time.Minute).Truncate(time.Second)
	var mu sync.Mutex
	requested := make(map[int]bool)
	early := make(map[int]bool)
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT1S" timeShiftBufferDepth="PT6S" minBufferTime="PT2S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate timescale="90000" presentationTimeOffset="%d" startNumber="1" initialization="init.mp4" media="$Number$-$Time$.m4s">
        <SegmentTimeline><S t="%d" d="180000" r="-1"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v0" bandwidth="1000000" codecs="avc1.4d401f" width="1280" height="720"/>
    </AdaptationSet>
  </Period>
</MPD>`, ast.UTC().Format(time.RFC3339), base, base)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/init.mp4" {
			w.Write(fmp4Init(90000))
			return
		}
		var n, tm int
		if _, err := fmt.Sscanf(r.URL.Path, "/%d-%d.m4s", &n, &tm); err != nil || n < 1 ||
			tm != base+(n-1)*180000 {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		// Segment n is available once it ends, n*2 s after AST.
		if time.Now().Before(ast.Add(time.Duration(n) * 2 * time.Second)) {
			early[n] = true
			http.NotFound(w, r)
			return
		}
		requested[n] = true
		w.Write(restartSegment(uint64(tm), 'A'))
	})
	origin := httptest.NewServer(mux)
	t.Cleanup(origin.Close)

	f := newFixture(t, withConfig(func(c *config.Config) {
		c.Origin = config.OriginConfig{PollInterval: 100 * time.Millisecond}
	}))
	f.createChannel("tl", ch.Config{SourceURL: origin.URL + "/manifest.mpd", Enabled: true})

	// A minute in at 2 s per segment, the live edge is past segment 30.
	edge := func() int { return int(time.Since(ast)/(2*time.Second)) + 1 }
	low := edge() - 3
	waitFor(t, fmt.Sprintf("a segment at or past %d to be requested", low), func() bool {
		mu.Lock()
		defer mu.Unlock()
		for n := range requested {
			if n >= low {
				return true
			}
		}
		return false
	})
	mu.Lock()
	defer mu.Unlock()
	for n := range requested {
		if n < low-1 {
			t.Errorf("segment %d requested; the window at ingest start began past %d", n, low-1)
		}
	}
	for n := range early {
		t.Errorf("segment %d requested before it ended", n)
	}
}
