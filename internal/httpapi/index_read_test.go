package httpapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
)

func TestMediaHandlersHonorIndexPublicationRules(t *testing.T) {
	// A live channel that keeps only a 5s window, so a later segment can
	// push an earlier one out of it.
	f := newFixture(t, withConfig(func(c *config.Config) { c.Window.Depth = 5 * time.Second }))
	f.createChannel("c", ch.Config{SourceURL: "http://127.0.0.1:0/a.mpd", KeepAllSegments: ch.BoolPtr(false)})
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ci := f.mgr.Get("c").Serving().Index
	ci.Period("0").AS("1").SetMediaType(index.MediaAudio) // keeps video committed
	ci.Commit(index.RepRef{PeriodID: "0", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, index.SegmentState{SegNo: 1, Path: write("1.ts", "pending-media"), InitPath: write("init.mp4", "pending-init")})
	if code, body := f.get("/v1/channels/c/init/0/v.mp4"); code != http.StatusOK || string(body) != "pending-init" {
		t.Fatalf("committed init: %d %q", code, body)
	}
	if code, _ := f.get("/v1/channels/c/segments/0/v/1.ts"); code != http.StatusNotFound {
		t.Fatalf("committed media status=%d", code)
	}
	// The audio segment that lets the barrier through arrives with the video
	// one, in the same publication.
	indextest.Publish(t, ci,
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, State: index.SegmentState{SegNo: 2, Path: write("2.ts", "published-media"), InitPath: write("init.mp4", "published-init"), EndPTS: 10, Timescale: 1}},
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "1", RepID: "a", MediaType: index.MediaAudio}, State: index.SegmentState{SegNo: 2, EndPTS: 10, Timescale: 1}},
	)
	if code, body := f.get("/v1/channels/c/init/0/v.mp4"); code != http.StatusOK || string(body) != "published-init" {
		t.Fatalf("published init: %d %q", code, body)
	}
	// The requested extension does not select the stored format.
	rec := f.do(httptest.NewRequest(http.MethodGet, "/v1/channels/c/segments/0/v/2.m4s", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "published-media" || rec.Header().Get("Content-Type") != "video/mp2t" {
		t.Fatalf("published media: %d %q %s", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	// Segment 3 moves the live edge to 20s, and segment 2, which ends at 10s,
	// leaves the 5s window.
	indextest.Publish(t, ci,
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, State: index.SegmentState{SegNo: 3, Path: write("3.ts", "later-media"), EndPTS: 20, Timescale: 1}},
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "1", RepID: "a", MediaType: index.MediaAudio}, State: index.SegmentState{SegNo: 3, EndPTS: 20, Timescale: 1}},
	)
	if code, _ := f.get("/v1/channels/c/segments/0/v/2.ts"); code != http.StatusNotFound {
		t.Fatalf("expired media status=%d", code)
	}
}
