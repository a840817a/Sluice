package httpapi

import (
	"context"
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
	cfg := config.Config{
		Store:  config.StoreConfig{DataDir: t.TempDir()},
		Window: config.WindowConfig{Depth: 5 * time.Second},
	}
	mgr := newTestManager(t, cfg)
	t.Cleanup(mgr.StopAll)
	rt, err := createChannel(mgr, context.Background(), "c", ch.Config{SourceURL: "http://origin.invalid/a.mpd", KeepAllSegments: ch.BoolPtr(false)})
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ci := rt.Serving().Index
	ci.Period("0").AS("1").SetMediaType(index.MediaAudio) // keeps video committed
	ci.Commit(index.RepRef{PeriodID: "0", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, index.SegmentState{SegNo: 1, Path: write("1.ts", "pending-media"), InitPath: write("init.mp4", "pending-init")})
	h := periodRouter(t, cfg, mgr)
	if code, body := get(t, h, "/v1/channels/c/init/0/v.mp4"); code != http.StatusOK || string(body) != "pending-init" {
		t.Fatalf("committed init: %d %q", code, body)
	}
	if code, _ := get(t, h, "/v1/channels/c/segments/0/v/1.ts"); code != http.StatusNotFound {
		t.Fatalf("committed media status=%d", code)
	}
	// The audio segment that lets the barrier through arrives with the video
	// one, in the same publication.
	indextest.Publish(t, ci,
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, State: index.SegmentState{SegNo: 2, Path: write("2.ts", "published-media"), InitPath: write("init.mp4", "published-init"), EndPTS: 10, Timescale: 1}},
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "1", RepID: "a", MediaType: index.MediaAudio}, State: index.SegmentState{SegNo: 2, EndPTS: 10, Timescale: 1}},
	)
	if code, body := get(t, h, "/v1/channels/c/init/0/v.mp4"); code != http.StatusOK || string(body) != "published-init" {
		t.Fatalf("published init: %d %q", code, body)
	}
	// The requested extension does not select the stored format.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/channels/c/segments/0/v/2.m4s", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "published-media" || rec.Header().Get("Content-Type") != "video/mp2t" {
		t.Fatalf("published media: %d %q %s", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	// Segment 3 moves the live edge to 20s, and segment 2, which ends at 10s,
	// leaves the 5s window.
	indextest.Publish(t, ci,
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "0", RepID: "v", MediaType: index.MediaVideo}, State: index.SegmentState{SegNo: 3, Path: write("3.ts", "later-media"), EndPTS: 20, Timescale: 1}},
		indextest.Seg{Ref: index.RepRef{PeriodID: "0", ASID: "1", RepID: "a", MediaType: index.MediaAudio}, State: index.SegmentState{SegNo: 3, EndPTS: 20, Timescale: 1}},
	)
	if code, _ := get(t, h, "/v1/channels/c/segments/0/v/2.ts"); code != http.StatusNotFound {
		t.Fatalf("expired media status=%d", code)
	}
}
