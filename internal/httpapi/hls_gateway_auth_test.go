package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// An HLS channel's playlists, segments and AES-128 key all carry the gateway
// auth header (ADR-0009), even when the key is fetched for decrypt-on-ingest.
func TestGatewayAuthHeaderReachesHLSKeyAndSegments(t *testing.T) {
	origin := startEncryptedOrigin(t, 3, true, nil)
	target, _ := url.Parse(origin.URL)
	rec := newHeaderRecorder()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := "playlist"
		switch {
		case strings.HasSuffix(r.URL.Path, ".bin"):
			kind = "key"
		case strings.HasSuffix(r.URL.Path, ".ts"):
			kind = "segment"
		}
		rec.record(kind, r.Header)
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)

	f := newFixture(t, withConfig(func(c *config.Config) {
		c.Origin = config.OriginConfig{AuthHeader: "X-Gateway-Auth", AuthValue: "gw-secret"}
	}))
	f.createChannel("enc", ch.Config{
		SourceType: ch.SourceHLS,
		KeyMode:    ch.KeyModeDecrypt,
		SourceURL:  front.URL + "/master.m3u8",
		Enabled:    true,
	})

	waitForOriginRequests(t, rec, "playlist", "key", "segment")
	for _, kind := range []string{"playlist", "key", "segment"} {
		for i, h := range rec.get(kind) {
			if got := h.Get("X-Gateway-Auth"); got != "gw-secret" {
				t.Errorf("%s request %d: X-Gateway-Auth = %q, want gw-secret", kind, i, got)
			}
		}
	}
}
