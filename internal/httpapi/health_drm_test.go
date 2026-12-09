package httpapi

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// drmSystems is a pair of DRM systems: reported by health, carried by a
// source, or signalled by a served manifest.
type drmSystems struct{ PlayReady, Widevine bool }

func (d drmSystems) and(o drmSystems) drmSystems {
	return drmSystems{d.PlayReady && o.PlayReady, d.Widevine && o.Widevine}
}

var drmSwitchRows = []struct {
	name string
	on   drmSystems
}{
	{"both", drmSystems{true, true}},
	{"pr", drmSystems{true, false}},
	{"wv", drmSystems{false, true}},
	{"none", drmSystems{false, false}},
}

// withCENCSystems adds a ContentProtection for each named system next to the
// fixtures' mp4protection one, as packagers for those systems write it.
func withCENCSystems(playReady, widevine bool) func(string) string {
	return func(mpd string) string {
		mpd = liveCENC(false)(mpd)
		var add string
		if playReady {
			add += `<ContentProtection schemeIdUri="urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95" value="MSPR 2.0"/>`
		}
		if widevine {
			add += `<ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed" value="Widevine"/>`
		}
		return strings.ReplaceAll(mpd, "<!-- Clear Key -->", add)
	}
}

var contentProtectionScheme = regexp.MustCompile(`<ContentProtection[^>]*\sschemeIdUri="([^"]*)"`)

// signalledIn is what the served DASH manifest of a channel whose switches
// are on signals: a system's own ContentProtection, or the common
// mp4protection one, which both systems key on. A manifest not served (404,
// 503) signals nothing.
func signalledIn(code int, mpd []byte, on drmSystems) drmSystems {
	var got drmSystems
	if code != http.StatusOK {
		return got
	}
	for _, m := range contentProtectionScheme.FindAllSubmatch(mpd, -1) {
		switch imdp.ClassifyScheme(string(m[1])) {
		case imdp.ContentProtectionPlayReady:
			got.PlayReady = true
		case imdp.ContentProtectionWidevine:
			got.Widevine = true
		case imdp.ContentProtectionCENC:
			got = drmSystems{true, true}
		}
	}
	return got.and(on)
}

func (f *fixture) healthDRM(id string) drmSystems {
	f.t.Helper()
	code, body := f.get("/v1/channels/" + id + "/health")
	if code != http.StatusOK {
		f.t.Fatalf("health %s: %d %s", id, code, body)
	}
	var h struct{ DRM drmSystems }
	if err := json.Unmarshal(body, &h); err != nil {
		f.t.Fatal(err)
	}
	return h.DRM
}

// Health reports a DRM system exactly when the channel's switch for it is on
// and the manifests the channel serves carry its protection: a player that
// configures a license server for every reported system then configures none
// for clear content, which Shaka would otherwise require a key system for
// whenever the content is live.
func TestHealthReportsTheDRMSystemsServed(t *testing.T) {
	type source struct {
		name    string
		cfg     func(on drmSystems) ch.Config
		carries drmSystems
		// ready is a path served once the channel has segments to play.
		ready string
	}
	dash := func(o *cencOrigin, keys ...string) func(drmSystems) ch.Config {
		return func(on drmSystems) ch.Config {
			c := ch.Config{SourceURL: o.srv.URL + "/manifest.mpd", Enabled: true,
				EnablePlayReady: ch.BoolPtr(on.PlayReady), EnableWidevine: ch.BoolPtr(on.Widevine)}
			if len(keys) > 0 {
				c.KeyMode, c.ContentKeys = ch.KeyModeDecrypt, keys
			}
			return c
		}
	}
	never := func(base ch.Config) func(drmSystems) ch.Config {
		return func(on drmSystems) ch.Config {
			base.Enabled, base.EnablePlayReady, base.EnableWidevine = true, ch.BoolPtr(on.PlayReady), ch.BoolPtr(on.Widevine)
			return base
		}
	}
	dashSegment := "segments/" + cencPeriod + "/v/4.m4s"
	hlsOrigin := startHLSOrigin(t, 3)
	sources := []source{
		{"clear", dash(startCENCOrigin(t, "clear", liveCENC(false))), drmSystems{}, dashSegment},
		{"cenc-both", dash(startCENCOrigin(t, "cenc", withCENCSystems(true, true))), drmSystems{true, true}, dashSegment},
		// The common mp4protection element signals PlayReady too.
		{"cenc-wv", dash(startCENCOrigin(t, "cenc", withCENCSystems(false, true))), drmSystems{true, true}, dashSegment},
		{"decrypt", dash(startCENCOrigin(t, "cenc", withCENCSystems(true, true)), cencVideoKey, cencAudioKey), drmSystems{}, dashSegment},
		{"hls", never(hlsChannelConfig(hlsOrigin.URL)), drmSystems{}, "segments/0/v0/2.ts"},
		// Before the first origin description nothing is served.
		{"early-dash", never(ch.Config{SourceURL: "http://127.0.0.1:1/never.mpd"}), drmSystems{}, ""},
		{"early-decrypt", never(ch.Config{SourceURL: "http://127.0.0.1:1/never.mpd",
			KeyMode: ch.KeyModeDecrypt, ContentKeys: []string{cencVideoKey}}), drmSystems{}, ""},
		{"early-hls", never(ch.Config{SourceType: ch.SourceHLS, SourceURL: "http://127.0.0.1:1/never.m3u8"}), drmSystems{}, ""},
	}

	f := newFixture(t)
	id := func(s source, sw string) string { return s.name + "-" + sw }
	for _, s := range sources {
		for _, sw := range drmSwitchRows {
			f.createChannel(id(s, sw.name), s.cfg(sw.on))
		}
	}
	check := func(f *fixture, stage string) {
		t.Helper()
		for _, s := range sources {
			for _, sw := range drmSwitchRows {
				cid := id(s, sw.name)
				got := f.healthDRM(cid)
				if want := s.carries.and(sw.on); got != want {
					t.Errorf("%s %s: health drm = %+v, want %+v", stage, cid, got, want)
				}
				code, mpd := f.get("/v1/channels/" + cid + "/manifest.mpd")
				if served := signalledIn(code, mpd, sw.on); got != served {
					t.Errorf("%s %s: health drm = %+v, but the served manifest (%d) signals %+v:\n%s", stage, cid, got, code, served, mpd)
				}
			}
		}
	}

	for _, s := range sources {
		if s.ready == "" {
			continue
		}
		for _, sw := range drmSwitchRows {
			f.waitServed("/v1/channels/" + id(s, sw.name) + "/" + s.ready)
		}
	}
	check(f, "live")

	for _, s := range sources {
		if s.ready == "" {
			continue
		}
		for _, sw := range drmSwitchRows {
			cid := id(s, sw.name)
			if w := f.admin(http.MethodPost, "/admin/api/channels/"+cid+"/transition-to-vod", nil); w.Code != http.StatusAccepted {
				t.Fatalf("transition %s: %d %s", cid, w.Code, w.Body)
			}
		}
	}
	for _, s := range sources {
		if s.ready == "" {
			continue
		}
		for _, sw := range drmSwitchRows {
			f.waitMode(id(s, sw.name), ch.ModeVOD.String())
		}
	}
	check(f, "vod")

	f = f.reboot()
	for _, s := range sources {
		if s.ready == "" {
			continue
		}
		for _, sw := range drmSwitchRows {
			f.waitMode(id(s, sw.name), ch.ModeVOD.String())
		}
	}
	check(f, "after restart")

	// A channel that is not running serves nothing.
	if got := f.healthDRM("gone"); got != (drmSystems{}) {
		t.Errorf("unknown channel: health drm = %+v, want neither", got)
	}
}
