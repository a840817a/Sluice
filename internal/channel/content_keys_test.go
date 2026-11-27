package channel

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testKeyA = "00112233445566778899aabbccddeeff:ffeeddccbbaa99887766554433221100"
	testKeyB = "10112233445566778899aabbccddeeff:0f0e0d0c0b0a09080706050403020100"
	// testKeyAOtherValue has testKeyA's KID and a different key.
	testKeyAOtherValue = "00112233445566778899aabbccddeeff:00000000000000000000000000000001"
)

func TestValidateContentKeyRules(t *testing.T) {
	const url = "http://example.com/live.mpd"
	cases := []struct {
		name    string
		cfg     Config
		wantErr string // substring; "" means accepted
	}{
		{"empty source type counts as dash", Config{SourceURL: url, KeyMode: KeyModeDecrypt},
			"needs at least one key"},
		{"dash decrypt with a key", Config{SourceURL: url, KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA}},
			""},
		{"dash decrypt with two keys", Config{SourceURL: url, SourceType: SourceDASH, KeyMode: KeyModeDecrypt,
			ContentKeys: []string{testKeyA, testKeyB}}, ""},
		{"dash decrypt with upper-case hex", Config{SourceURL: url, KeyMode: KeyModeDecrypt,
			ContentKeys: []string{strings.ToUpper(testKeyA)}}, ""},
		{"dash decrypt malformed key", Config{SourceURL: url, KeyMode: KeyModeDecrypt, ContentKeys: []string{"abc"}},
			"content_keys[0]"},
		{"dash decrypt short hex", Config{SourceURL: url, KeyMode: KeyModeDecrypt,
			ContentKeys: []string{testKeyA, "0011:2233"}}, "content_keys[1]"},
		{"duplicate KID with a different key", Config{SourceURL: url, KeyMode: KeyModeDecrypt,
			ContentKeys: []string{testKeyA, testKeyAOtherValue}}, "duplicate KID"},
		{"duplicate KID differing only in case", Config{SourceURL: url, KeyMode: KeyModeDecrypt,
			ContentKeys: []string{testKeyA, strings.ToUpper(testKeyA)}}, "duplicate KID"},
		{"dash passthrough with keys", Config{SourceURL: url, KeyMode: KeyModePassthrough, ContentKeys: []string{testKeyA}},
			"only allowed for a dash source with key_mode decrypt"},
		{"dash default mode with keys", Config{SourceURL: url, ContentKeys: []string{testKeyA}},
			"only allowed for a dash source with key_mode decrypt"},
		{"hls decrypt with keys", Config{SourceURL: url, SourceType: SourceHLS, KeyMode: KeyModeDecrypt,
			ContentKeys: []string{testKeyA}}, "only allowed for a dash source with key_mode decrypt"},
		{"hls passthrough with keys", Config{SourceURL: url, SourceType: SourceHLS, KeyMode: KeyModePassthrough,
			ContentKeys: []string{testKeyA}}, "only allowed for a dash source with key_mode decrypt"},
		{"hls decrypt without keys stays valid", Config{SourceURL: url, SourceType: SourceHLS, KeyMode: KeyModeDecrypt},
			""},
		{"dash passthrough stays valid", Config{SourceURL: url, KeyMode: KeyModePassthrough}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateCreate(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
			}
			// An error must never echo key digits.
			for _, k := range tc.cfg.ContentKeys {
				if _, v, _ := strings.Cut(strings.ToLower(k), ":"); len(v) == 32 && strings.Contains(strings.ToLower(err.Error()), v) {
					t.Errorf("error %q contains a key value", err)
				}
			}
		})
	}
}

func TestStoreKeepsContentKeysAndClonesThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "channels.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	in := Config{SourceURL: "http://o/a.mpd", KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA}}
	if err := s.Put("c", in); err != nil {
		t.Fatal(err)
	}
	in.ContentKeys[0] = "mutated"
	got, _ := s.Get("c")
	if got.ContentKeys[0] != testKeyA {
		t.Errorf("stored key aliased the caller's slice: %q", got.ContentKeys[0])
	}
	got.ContentKeys[0] = "mutated"
	again, _ := s.Get("c")
	if again.ContentKeys[0] != testKeyA {
		t.Error("Get returned the store's own slice")
	}
	s2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if reload, _ := s2.Get("c"); len(reload.ContentKeys) != 1 || reload.ContentKeys[0] != testKeyA {
		t.Errorf("reloaded ContentKeys = %v", reload.ContentKeys)
	}
}

// An edit replaces what the operator owns, but not the key mode or the keys.
func TestMergedOperatorConfigPreservesKeyModeAndKeys(t *testing.T) {
	current := Config{SourceURL: "http://o/a.mpd", KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA}}
	requested := Config{SourceURL: "http://o/b.mpd", KeyMode: KeyModePassthrough,
		ContentKeys: []string{testKeyB}, Title: "new"}
	got := mergedOperatorConfig(requested, current, false)
	if got.KeyMode != KeyModeDecrypt {
		t.Errorf("KeyMode = %q, want decrypt", got.KeyMode)
	}
	if len(got.ContentKeys) != 1 || got.ContentKeys[0] != testKeyA {
		t.Errorf("ContentKeys = %v, want the stored key only", got.ContentKeys)
	}
	if got.Title != "new" || got.SourceURL != "http://o/b.mpd" {
		t.Error("operator-owned fields were not applied")
	}
	got.ContentKeys[0] = "mutated"
	if current.ContentKeys[0] != testKeyA {
		t.Error("merged config aliases the stored key slice")
	}
}

func TestPublicConfigHidesKeyValues(t *testing.T) {
	cfg := Config{SourceURL: "http://o/a.mpd", KeyMode: KeyModeDecrypt, ContentKeys: []string{testKeyA, testKeyB}}
	b, err := json.Marshal(cfg.Public())
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{testKeyA, testKeyB} {
		_, val, _ := strings.Cut(k, ":")
		if strings.Contains(string(b), val) {
			t.Errorf("public config contains key value %s: %s", val, b)
		}
	}
	if !strings.Contains(string(b), `"content_key_ids":["00112233445566778899aabbccddeeff","10112233445566778899aabbccddeeff"]`) {
		t.Errorf("public config lacks content_key_ids: %s", b)
	}
	if strings.Contains(string(b), `"content_keys"`) {
		t.Errorf("public config has a content_keys field: %s", b)
	}
	if len(cfg.ContentKeys) != 2 {
		t.Error("Public mutated its receiver")
	}
}

// A stored key list that does not read back whole yields no key set at all:
// skipping one entry would let the duplicate check and decryption see
// different keys.
func TestContentKeySetRejectsDamagedStore(t *testing.T) {
	ok := Config{ContentKeys: []string{testKeyA, testKeyB}}
	set, err := ok.ContentKeySet()
	if err != nil || len(set) != 2 {
		t.Fatalf("ContentKeySet = %d keys, %v; want 2, nil", len(set), err)
	}
	for name, keys := range map[string][]string{
		"unparsable entry": {testKeyA, "not-a-key"},
		"duplicate KID":    {testKeyA, testKeyAOtherValue},
	} {
		set, err := Config{ContentKeys: keys}.ContentKeySet()
		if err == nil || set != nil {
			t.Errorf("%s: ContentKeySet = %v, %v; want nil and an error", name, set, err)
		}
		if err != nil && strings.Contains(err.Error(), "ffeeddcc") {
			t.Errorf("%s: error holds key digits: %v", name, err)
		}
		if ids := (Config{ContentKeys: keys}).ContentKeyIDs(); ids != nil {
			t.Errorf("%s: ContentKeyIDs = %v, want none", name, ids)
		}
	}
}
