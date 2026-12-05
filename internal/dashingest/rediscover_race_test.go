package dashingest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// gatedOrigin serves one SegmentBase file and, while armed, holds a request
// until released, telling the test it arrived.
type gatedOrigin struct {
	file []byte

	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

func (g *gatedOrigin) arm() (entered, release chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed = true
	g.entered, g.release = make(chan struct{}), make(chan struct{})
	return g.entered, g.release
}

func (g *gatedOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	armed, entered, release := g.armed, g.entered, g.release
	g.armed = false
	g.mu.Unlock()
	if armed {
		close(entered)
		<-release
	}
	var start, end uint64
	if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
		w.Write(g.file)
		return
	}
	end = min(end, uint64(len(g.file))-1)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(g.file)))
	w.WriteHeader(http.StatusPartialContent)
	w.Write(g.file[start : end+1])
}

// liveMPDWithSegmentBase is liveMPD's v0 (AdaptationSet "0", count segments
// from startNumber) plus a SegmentBase representation in AdaptationSet "1",
// whose sidx discoverTasks reads from fileURL on every poll: the seam that
// holds a poll between its copy of lastKnown and its push loop.
func liveMPDWithSegmentBase(t *testing.T, startNumber, count int, fileURL string, idxStart, idxEnd uint64) *imdp.ParsedMPD {
	t.Helper()
	return parseMPD(t, fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT2S" timeShiftBufferDepth="PT600S">
  <Period id="p0" start="PT0S">
    <AdaptationSet mimeType="video/mp4">
      <SegmentTemplate timescale="1" startNumber="%d" initialization="init.mp4" media="$Number$.m4s">
        <SegmentTimeline><S t="0" d="2" r="%d"/></SegmentTimeline>
      </SegmentTemplate>
      <Representation id="v0" bandwidth="1"/>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4">
      <Representation id="sb" bandwidth="1">
        <BaseURL>%s</BaseURL>
        <SegmentBase timescale="90000" indexRange="%d-%d">
          <Initialization range="0-%d"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, ast0.UTC().Format("2006-01-02T15:04:05Z"), startNumber, count-1, fileURL, idxStart, idxEnd, sbInitSize-1))
}

// drainRep returns the numbers of every queued task of representation rep.
func drainRep(b *queue.Broker, rep string) []uint64 {
	var out []uint64
	for t := b.Pop(); t != nil; t = b.Pop() {
		if t.RepID == rep {
			out = append(out, t.SegNo)
		}
		t.Finish()
	}
	slices.Sort(out)
	return out
}

// After Rediscover for a representation whose segments 16 and 17 were
// enqueued and dropped unstored, the polls that follow must offer them again
// while the MPD lists them. "during" calls Rediscover while poll 2 is held
// inside discoverTasks; "before" and "after" are the controls.
//
// Nothing above 15 is stored in polls 2-4: the new segments are still in
// flight, or withheld too (a key rotated). That keeps the index's storedMax
// at 15, the condition under which holdings.wants relies on lastKnown alone.
func TestRediscoverDuringAPollIsNotLost(t *testing.T) {
	for _, when := range []string{"before", "during", "after"} {
		t.Run(when, func(t *testing.T) {
			file, idxStart, idxEnd := segmentBaseFile(t, 1000, 2000, 1500)
			gate := &gatedOrigin{file: file}
			srv := httptest.NewServer(gate)
			defer srv.Close()
			mpd := func(count int) *imdp.ParsedMPD {
				return liveMPDWithSegmentBase(t, 10, count, srv.URL+"/audio.mp4", idxStart, idxEnd)
			}

			ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
			broker := queue.NewBroker(10000)
			w := NewWatcher(config.Config{Store: config.StoreConfig{DataDir: t.TempDir()}}, "ch", nil, ci, broker)
			v0 := queue.RepKey("ch", "p0", "0", "v0")
			ctx := context.Background()

			// Poll 1: 10..17.
			w.processMPD(ctx, mpd(8), nil)
			if got := drainRep(broker, "v0"); !slices.Equal(got, seq(10, 17)) {
				t.Fatalf("poll 1 queued %v, want 10..17", got)
			}
			// 10..15 stored; 16 and 17 dropped unstored (withheld).
			for _, n := range seq(10, 15) {
				ci.Commit(index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: "video"},
					index.SegmentState{SegNo: n, StartPTS: int64(n) * 2, EndPTS: int64(n)*2 + 2, Timescale: 1})
			}

			var offered []uint64
			// Poll 2: 10..18, one new segment.
			switch when {
			case "before":
				w.Rediscover([]string{v0})
				w.processMPD(ctx, mpd(9), nil)
			case "during":
				entered, release := gate.arm()
				done := make(chan struct{})
				go func() {
					defer close(done)
					w.processMPD(ctx, mpd(9), nil)
				}()
				<-entered // poll 2 has copied lastKnown and is reading the sidx
				w.Rediscover([]string{v0})
				close(release)
				<-done
			case "after":
				w.processMPD(ctx, mpd(9), nil)
				w.Rediscover([]string{v0})
			}
			poll2 := drainRep(broker, "v0")
			offered = append(offered, poll2...)
			w.mu.Lock()
			lk := w.lastKnown[v0]
			w.mu.Unlock()
			t.Logf("poll 2 queued %v; lastKnown[v0] after it = %d", poll2, lk)

			// Polls 3 and 4: the live edge moves on (19, 20).
			for _, count := range []int{10, 11} {
				w.processMPD(ctx, mpd(count), nil)
				got := drainRep(broker, "v0")
				t.Logf("poll with 10..%d queued %v", 9+count, got)
				offered = append(offered, got...)
			}
			for _, n := range []uint64{16, 17} {
				if !slices.Contains(offered, n) {
					t.Errorf("segment %d, withheld and Rediscovered, was never offered again in polls 2-4 (offered %v)", n, offered)
				}
			}
		})
	}
}
