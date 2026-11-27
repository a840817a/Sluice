package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

const (
	keyA = "00112233445566778899aabbccddeeff:ffeeddccbbaa99887766554433221100"
	keyB = "10112233445566778899aabbccddeeff:0f0e0d0c0b0a09080706050403020100"
	keyC = "20112233445566778899aabbccddeeff:1f1e1d1c1b1a19181716151413121110"
	// keyAAgain repeats keyA's KID under a different key value.
	keyAAgain = "00112233445566778899aabbccddeeff:00000000000000000000000000000009"
)

// keyValue is the part of "kid:key" that must never leave the gateway.
func keyValue(k string) string { _, v, _ := strings.Cut(k, ":"); return v }
func keyKID(k string) string   { kid, _, _ := strings.Cut(k, ":"); return kid }

// dashDecryptChannel is a stored DASH channel in decrypt mode. Tests write it
// straight to the store when the channel need not run.
func dashDecryptChannel(keys ...string) ch.Config {
	return ch.Config{
		SourceURL:   "http://127.0.0.1:1/live.mpd",
		KeyMode:     ch.KeyModeDecrypt,
		ContentKeys: keys,
		Enabled:     true,
	}
}

// storedFixture is a gateway holding channel id in its store without
// running it, as a channel left stopped is.
func storedFixture(t *testing.T, id string, cfg ch.Config) *fixture {
	t.Helper()
	f := newFixture(t, withStoredChannel(id, cfg))
	if err := f.mgr.Stop(id); err != nil {
		t.Fatal(err)
	}
	return f
}

// postKeys adds keys to channel id; a string body is sent as it is.
func postKeys(f *fixture, id string, body any) *httptest.ResponseRecorder {
	if b, ok := body.(string); ok {
		body = strings.NewReader(b)
	}
	return f.admin(http.MethodPost, "/admin/api/channels/"+id+"/keys", body)
}

func storedKeys(t *testing.T, f *fixture, id string) []string {
	t.Helper()
	cfg, ok := f.store.Get(id)
	if !ok {
		t.Fatalf("channel %q missing from the store", id)
	}
	return cfg.ContentKeys
}

// hasChannel reports whether the admin API knows channel id.
func hasChannel(f *fixture, id string) bool {
	return f.admin(http.MethodGet, "/admin/api/channels/"+id+"/status", nil).Code == http.StatusOK
}

// assertNoKeyValues fails if body holds the value half of any key.
func assertNoKeyValues(t *testing.T, what, body string, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if strings.Contains(strings.ToLower(body), keyValue(k)) {
			t.Errorf("%s contains a key value (%s...):\n%s", what, keyValue(k)[:6], body)
		}
	}
}

func TestAdminListNeverShowsKeyValues(t *testing.T) {
	f := storedFixture(t, "d", dashDecryptChannel(keyA, keyB))
	w := f.admin(http.MethodGet, "/admin/api/channels", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	assertNoKeyValues(t, "channel list", body, keyA, keyB)
	if strings.Contains(body, `"content_keys"`) {
		t.Errorf("channel list has a content_keys field:\n%s", body)
	}
	var got map[string]struct {
		Config struct {
			KeyMode       string   `json:"key_mode"`
			ContentKeyIDs []string `json:"content_key_ids"`
		} `json:"config"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{keyKID(keyA), keyKID(keyB)}
	if !slices.Equal(got["d"].Config.ContentKeyIDs, want) || got["d"].Config.KeyMode != "decrypt" {
		t.Errorf("config = %+v, want key_mode decrypt and content_key_ids %v", got["d"].Config, want)
	}
}

func TestAdminCreateRejectsContentKeysOnHLS(t *testing.T) {
	f := newFixture(t)

	for name, body := range map[string]map[string]any{
		"keys on an hls channel": {"id": "bad", "source_url": "http://127.0.0.1:1/m.m3u8", "source_type": "hls",
			"content_keys": []string{keyA}},
	} {
		t.Run(name, func(t *testing.T) {
			w := f.admin(http.MethodPost, "/admin/api/channels", body)
			if w.Code != http.StatusBadRequest {
				t.Errorf("got %d %s, want 400", w.Code, w.Body.String())
			}
			assertNoKeyValues(t, "error body", w.Body.String(), keyA)
		})
	}
	if hasChannel(f, "bad") {
		t.Error("a rejected create left a channel behind")
	}
}

func TestAdminAddKeys(t *testing.T) {
	type want struct {
		code int
		kids []string // added_kids on 200
		keys []string // stored keys afterwards
	}
	cases := []struct {
		name string
		seed ch.Config
		body any
		want want
	}{
		{"adds keys", dashDecryptChannel(keyA), map[string]any{"content_keys": []string{keyB, keyC}},
			want{http.StatusOK, []string{keyKID(keyB), keyKID(keyC)}, []string{keyA, keyB, keyC}}},
		{"upper-case input is stored normalised", dashDecryptChannel(keyA),
			map[string]any{"content_keys": []string{strings.ToUpper(keyB)}},
			want{http.StatusOK, []string{keyKID(keyB)}, []string{keyA, keyB}}},
		{"existing KID is a conflict", dashDecryptChannel(keyA), map[string]any{"content_keys": []string{keyAAgain}},
			want{http.StatusConflict, nil, []string{keyA}}},
		// Atomic: the new key is not stored because a later one conflicts.
		{"conflict adds nothing", dashDecryptChannel(keyA), map[string]any{"content_keys": []string{keyB, keyAAgain, keyC}},
			want{http.StatusConflict, nil, []string{keyA}}},
		{"duplicate within the request", dashDecryptChannel(keyA), map[string]any{"content_keys": []string{keyB, keyB}},
			want{http.StatusBadRequest, nil, []string{keyA}}},
		{"malformed key adds nothing", dashDecryptChannel(keyA), map[string]any{"content_keys": []string{keyB, "bogus"}},
			want{http.StatusBadRequest, nil, []string{keyA}}},
		{"empty list", dashDecryptChannel(keyA), map[string]any{"content_keys": []string{}},
			want{http.StatusBadRequest, nil, []string{keyA}}},
		{"no list", dashDecryptChannel(keyA), map[string]any{},
			want{http.StatusBadRequest, nil, []string{keyA}}},
		{"not json", dashDecryptChannel(keyA), "{",
			want{http.StatusBadRequest, nil, []string{keyA}}},
		{"dash passthrough channel", ch.Config{SourceURL: "http://127.0.0.1:1/a.mpd", Enabled: true},
			map[string]any{"content_keys": []string{keyB}}, want{http.StatusBadRequest, nil, nil}},
		{"hls decrypt channel", ch.Config{SourceURL: "http://127.0.0.1:1/a.m3u8", SourceType: ch.SourceHLS,
			KeyMode: ch.KeyModeDecrypt, Enabled: true},
			map[string]any{"content_keys": []string{keyB}}, want{http.StatusBadRequest, nil, nil}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := storedFixture(t, "d", tc.seed)
			w := postKeys(f, "d", tc.body)
			if w.Code != tc.want.code {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body.String(), tc.want.code)
			}
			assertNoKeyValues(t, "response", w.Body.String(), keyA, keyB, keyC, keyAAgain)
			if tc.want.code == http.StatusOK {
				var resp struct {
					AddedKIDs []string `json:"added_kids"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(resp.AddedKIDs, tc.want.kids) {
					t.Errorf("added_kids = %v, want %v", resp.AddedKIDs, tc.want.kids)
				}
			}
			if got := storedKeys(t, f, "d"); !slices.Equal(got, tc.want.keys) {
				t.Errorf("stored keys = %v, want %v", got, tc.want.keys)
			}
		})
	}
}

func TestAdminAddKeysUnknownChannel(t *testing.T) {
	f := newFixture(t)
	if w := postKeys(f, "nope", map[string]any{"content_keys": []string{keyA}}); w.Code != http.StatusNotFound {
		t.Errorf("got %d %s, want 404", w.Code, w.Body.String())
	}
}

// Added keys reach the running channel without a restart, and survive the
// next edit.
func TestAdminAddKeysHotAppliesToRunningChannel(t *testing.T) {
	f := newFixture(t, withStoredChannel("d", dashDecryptChannel(keyA)))
	started := f.waitStatus("d", "the channel to run", func(st ch.ChannelStatus) bool {
		return st.Running && st.Progress != nil
	}).Progress.StartedAt

	if w := postKeys(f, "d", map[string]any{"content_keys": []string{keyB}}); w.Code != http.StatusOK {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	if now := f.status("d").Progress; now == nil || !now.StartedAt.Equal(started) {
		t.Error("adding keys replaced the runtime")
	}
	if got := f.runningConfig("d").ContentKeys; !slices.Equal(got, []string{keyA, keyB}) {
		t.Errorf("running config keys = %v, want both", got)
	}

	w := f.admin(http.MethodPut, "/admin/api/channels/d",
		map[string]any{"source_url": "http://127.0.0.1:1/live.mpd", "title": "x"})
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body.String())
	}
	if got := storedKeys(t, f, "d"); !slices.Equal(got, []string{keyA, keyB}) {
		t.Errorf("stored keys after an edit = %v, want both", got)
	}
	if got := f.runningConfig("d").ContentKeys; !slices.Equal(got, []string{keyA, keyB}) {
		t.Errorf("running keys after an edit = %v, want both", got)
	}
}
