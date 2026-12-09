package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

// drmSwitches reads a config's two switches as stored, telling an absent one
// apart from an explicit value.
func drmSwitches(cfg ch.Config) string {
	s := func(b *bool) string {
		if b == nil {
			return "nil"
		}
		if *b {
			return "on"
		}
		return "off"
	}
	return "playready " + s(cfg.EnablePlayReady) + ", widevine " + s(cfg.EnableWidevine)
}

// listedSwitches reads channel id's switches as the admin channel list shows
// them (ChannelInfo).
func (f *fixture) listedSwitches(id string) string {
	f.t.Helper()
	w := f.admin(http.MethodGet, "/admin/api/channels", nil)
	if w.Code != http.StatusOK {
		f.t.Fatalf("GET channels: %d %s", w.Code, w.Body)
	}
	all := decode[map[string]ch.ChannelInfo](f.t, w)
	info, ok := all[id]
	if !ok {
		f.t.Fatalf("channel %s is not listed", id)
	}
	return drmSwitches(info.Config.Config)
}

var schemeAttr = regexp.MustCompile(`<ContentProtection[^>]*\sschemeIdUri="([^"]*)"`)

// servedSchemes lists the ContentProtection schemes of channel id's served
// manifest, in document order.
func (f *fixture) servedSchemes(id string) []string {
	f.t.Helper()
	mpd := f.waitServed("/v1/channels/" + id + "/manifest.mpd")
	var out []string
	for _, m := range schemeAttr.FindAllSubmatch(mpd, -1) {
		out = append(out, string(m[1]))
	}
	return out
}

// A create request that leaves the DRM switches out gets both off, exactly
// as if it had sent false; one that sends true gets them on, as before.
func TestCreateWithoutDRMSwitchesTurnsThemOff(t *testing.T) {
	o := startCENCOrigin(t, "cenc", withCENCSystems(true, true))
	f := newFixture(t)
	src := o.srv.URL + "/manifest.mpd"
	f.createChannel("omitted", ch.Config{SourceURL: src, Enabled: true})
	f.createChannel("off", ch.Config{SourceURL: src, Enabled: true, EnablePlayReady: ch.BoolPtr(false), EnableWidevine: ch.BoolPtr(false)})
	f.createChannel("on", ch.Config{SourceURL: src, Enabled: true, EnablePlayReady: ch.BoolPtr(true), EnableWidevine: ch.BoolPtr(true)})

	for id, want := range map[string]string{
		"omitted": "playready off, widevine off",
		"off":     "playready off, widevine off",
		"on":      "playready on, widevine on",
	} {
		stored, ok := f.store.Get(id)
		if !ok {
			t.Fatalf("%s not stored", id)
		}
		if got := drmSwitches(stored); got != want {
			t.Errorf("%s stored: %s, want %s", id, got, want)
		}
		if got := drmSwitches(f.runningConfig(id)); got != want {
			t.Errorf("%s running: %s, want %s", id, got, want)
		}
		if got := f.listedSwitches(id); got != want {
			t.Errorf("%s listed: %s, want %s", id, got, want)
		}
	}

	for _, id := range []string{"omitted", "off", "on"} {
		f.waitServed("/v1/channels/" + id + "/" + "segments/" + cencPeriod + "/v/4.m4s")
	}
	omitted, off, on := f.servedSchemes("omitted"), f.servedSchemes("off"), f.servedSchemes("on")
	if !slices.Equal(omitted, off) {
		t.Errorf("served ContentProtection, omitted %q, explicit false %q: want the same", omitted, off)
	}
	for _, s := range omitted {
		if strings.Contains(s, "9a04f079") || strings.Contains(s, "edef8ba9") || strings.Contains(s, "mp4protection") {
			t.Errorf("a channel created without the switches serves %s", s)
		}
	}
	if len(on) <= len(off) {
		t.Errorf("served ContentProtection with both on %q, want more than with both off %q", on, off)
	}
	if got, want := f.healthDRM("omitted"), (drmSystems{}); got != want {
		t.Errorf("health drm omitted = %+v, want %+v", got, want)
	}
	if got, want := f.healthDRM("on"), (drmSystems{true, true}); got != want {
		t.Errorf("health drm on = %+v, want %+v", got, want)
	}
}

// A channels.json written before the switches existed leaves them out: such a
// channel had both systems on, and keeps them on. Explicit values stay as
// written.
func TestStoredChannelWithoutDRMSwitchesKeepsThemOn(t *testing.T) {
	dir := t.TempDir()
	stored := `{
  "legacy": {"source_url": "http://127.0.0.1:1/a.mpd", "enabled": true},
  "off": {"source_url": "http://127.0.0.1:1/b.mpd", "enabled": true, "enable_playready": false, "enable_widevine": false},
  "on": {"source_url": "http://127.0.0.1:1/c.mpd", "enabled": true, "enable_playready": true, "enable_widevine": true}
}`
	if err := os.WriteFile(filepath.Join(dir, "channels.json"), []byte(stored), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, withDataDir(dir))
	for id, want := range map[string]string{
		"legacy": "playready on, widevine on",
		"off":    "playready off, widevine off",
		"on":     "playready on, widevine on",
	} {
		cfg, ok := f.store.Get(id)
		if !ok {
			t.Fatalf("%s not loaded", id)
		}
		if got := drmSwitches(cfg); got != want {
			t.Errorf("%s loaded: %s, want %s", id, got, want)
		}
		if got := drmSwitches(f.runningConfig(id)); got != want {
			t.Errorf("%s running: %s, want %s", id, got, want)
		}
		if got := f.listedSwitches(id); got != want {
			t.Errorf("%s listed: %s, want %s", id, got, want)
		}
	}
}

// An edit that leaves the DRM switches out gets the default, as a create
// does: a channel that had them on has them off after it.
func TestEditWithoutDRMSwitchesTurnsThemOff(t *testing.T) {
	f := newFixture(t)
	const src = "http://127.0.0.1:1/m.mpd"
	f.createChannel("c", ch.Config{SourceURL: src, Enabled: true, EnablePlayReady: ch.BoolPtr(true), EnableWidevine: ch.BoolPtr(true)})
	if w := f.admin(http.MethodPut, "/admin/api/channels/c", map[string]any{"source_url": src, "title": "renamed"}); w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	stored, _ := f.store.Get("c")
	if got, want := drmSwitches(stored), "playready off, widevine off"; got != want {
		t.Errorf("after an edit without the switches: %s, want %s", got, want)
	}
}

// The admin UI's edit of an HLS channel, whose form has no DRM section,
// sends the switches as the channel has them, and the edit keeps them.
func TestAdminUIEditOfAnHLSChannelKeepsItsDRMSwitches(t *testing.T) {
	f := newFixture(t)
	const src = "http://127.0.0.1:1/master.m3u8"
	for _, on := range []bool{true, false} {
		id := map[bool]string{true: "on", false: "off"}[on]
		f.createChannel(id, ch.Config{SourceType: ch.SourceHLS, SourceURL: src, Enabled: true,
			EnablePlayReady: ch.BoolPtr(on), EnableWidevine: ch.BoolPtr(on)})
		// What channelBody sends for it (admin_test.cjs pins that side).
		body := map[string]any{"title": "renamed", "source_type": "hls", "key_mode": "passthrough", "source_url": src,
			"history": "", "enabled": true, "fetch_headers": []any{}, "enable_playready": on, "enable_widevine": on}
		if w := f.admin(http.MethodPut, "/admin/api/channels/"+id, body); w.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", id, w.Code, w.Body)
		}
		stored, _ := f.store.Get(id)
		want := map[bool]string{true: "playready on, widevine on", false: "playready off, widevine off"}[on]
		if got := drmSwitches(stored); got != want || stored.Title != "renamed" {
			t.Errorf("%s after the edit: %s, title %q; want %s, renamed", id, got, stored.Title, want)
		}
	}
}

// The same edit keeps the rest of the DRM section too: the form sends the
// licence servers, headers and forward_client_ip as the channel has them.
func TestAdminUIEditOfAnHLSChannelKeepsItsLicenceSettings(t *testing.T) {
	f := newFixture(t)
	const src = "http://127.0.0.1:1/master.m3u8"
	headers := []ch.Header{{Name: "X-Licence", Value: "secret"}}
	f.createChannel("hls", ch.Config{SourceType: ch.SourceHLS, SourceURL: src, Enabled: true,
		PlayReadyLicenseURL: "http://127.0.0.1:1/pr", WidevineLicenseURL: "http://127.0.0.1:1/wv",
		LicenseHeaders: headers, ForwardClientIP: true})
	// What channelBody sends for it (admin_test.cjs pins that side).
	body := map[string]any{"title": "renamed", "source_type": "hls", "key_mode": "passthrough", "source_url": src,
		"history": "", "enabled": true, "fetch_headers": []any{},
		"playready_license_url": "http://127.0.0.1:1/pr", "widevine_license_url": "http://127.0.0.1:1/wv",
		"license_headers": []any{map[string]any{"name": "X-Licence", "value": "secret"}}, "forward_client_ip": true}
	if w := f.admin(http.MethodPut, "/admin/api/channels/hls", body); w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body)
	}
	stored, _ := f.store.Get("hls")
	if stored.Title != "renamed" || stored.PlayReadyLicenseURL != "http://127.0.0.1:1/pr" ||
		stored.WidevineLicenseURL != "http://127.0.0.1:1/wv" || !slices.Equal(stored.LicenseHeaders, headers) || !stored.ForwardClientIP {
		t.Errorf("after the edit: title %q, %q, %q, %v, forward %v; want them as created",
			stored.Title, stored.PlayReadyLicenseURL, stored.WidevineLicenseURL, stored.LicenseHeaders, stored.ForwardClientIP)
	}
}
