package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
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
