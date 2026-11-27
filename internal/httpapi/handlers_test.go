package httpapi

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/hlsdesc"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	"github.com/a840817a/sluice/internal/presentation"
)

func TestHandleManifest_ChannelNotFound(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.get("/v1/channels/noexist/manifest.mpd"); code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", code)
	}
}

func TestHandleSegment_ChannelNotFound(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.get("/v1/channels/noexist/segments/0/r0/000000001.m4s"); code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", code)
	}
}

func TestHandleSegment_MalformedSegFile(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.get("/v1/channels/ch1/segments/0/r0/notanumber.m4s"); code != http.StatusNotFound {
		t.Errorf("expected 404 for malformed seg file, got %d", code)
	}
}

func TestHandleInit_ChannelNotFound(t *testing.T) {
	f := newFixture(t)
	if code, _ := f.get("/v1/channels/noexist/init/0/r0.mp4"); code != http.StatusNotFound {
		t.Errorf("expected 404, got %d", code)
	}
}

func TestHandleLicense_DisabledDRM(t *testing.T) {
	f := newFixture(t)
	f.createChannel("ch1", ch.Config{
		SourceURL:           "http://127.0.0.1:0/live.mpd",
		PlayReadyLicenseURL: "http://example.com/pr",
		EnablePlayReady:     ch.BoolPtr(false),
		Enabled:             true,
	})

	w := f.do(httptest.NewRequest(http.MethodPost, "/v1/channels/ch1/license/playready", nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled PlayReady, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleChannelHealth_UnknownChannel(t *testing.T) {
	f := newFixture(t)
	w := f.do(httptest.NewRequest(http.MethodGet, "/v1/channels/noexist/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	resp := decode[struct {
		ChannelID string `json:"channel_id"`
		Running   bool   `json:"running"`
	}](t, w)
	if resp.Running {
		t.Error("expected running=false for unknown channel")
	}
	if resp.ChannelID != "noexist" {
		t.Errorf("expected channel_id=noexist, got %q", resp.ChannelID)
	}
}

// The manager renders VOD output and the server renders live playlists; both
// advertise a sticky target duration, and the manager clears it when a channel
// is deleted. That only works if they are the same generator.
func TestServerSharesTheManagersGenerator(t *testing.T) {
	f := newFixture(t)
	if got := NewServer(f.cfg, f.mgr).presentations; got != f.mgr.Presentations() {
		t.Error("the server renders with its own presentation generator, not the manager's")
	}
}

// A channel created again under a deleted one's ID is a new channel, so its
// playlists are not held to the target duration the old one advertised.
func TestDeleteForgetsTheChannelsAdvertisedTargetDuration(t *testing.T) {
	f := newFixture(t, withStoredChannel("gone1", ch.Config{SourceURL: "http://origin.invalid/live.m3u8"}))
	render := func(segSeconds int64) string {
		ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
		indextest.Publish(t, ci, indextest.Segs(
			index.RepRef{PeriodID: "0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo},
			index.SegmentState{SegNo: 0, EndPTS: segSeconds * 1000, Timescale: 1000,
				Path: "/d/0.m4s", InitPath: "/d/init.mp4"})...)
		out, err := f.mgr.Presentations().Media(presentation.Channel{
			ID: "gone1", Index: ci, IsHLSSource: true, ConfigIsHLS: true,
			Tracks: presentation.Tracks{
				Variants: []hlsdesc.Variant{{RepID: "v0", Bandwidth: 1000000}},
				Ready:    true, ServesHLS: true, ServesDASH: true,
			},
		}, "v0")
		if err != nil {
			t.Fatalf("Media: %v", err)
		}
		m := regexp.MustCompile(`#EXT-X-TARGETDURATION:(\d+)`).FindSubmatch(out)
		if m == nil {
			t.Fatalf("no target duration in %s", out)
		}
		return string(m[1])
	}

	if got := render(10); got != "10" {
		t.Fatalf("first target duration = %s, want 10", got)
	}
	if got := render(4); got != "10" {
		t.Fatalf("a shorter reload advertised %s, want it held at 10", got)
	}
	if w := f.admin(http.MethodDelete, "/admin/api/channels/gone1", nil); w.Code >= 300 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if got := render(4); got != "4" {
		t.Errorf("target duration after the channel was deleted = %s, want 4", got)
	}
}
