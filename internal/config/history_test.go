package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseHistory(t *testing.T) {
	const gib = uint64(1) << 30
	type want struct {
		age   time.Duration
		bytes uint64
	}
	cases := []struct {
		name    string
		in      HistoryConfig
		want    want
		errKey  string // "" for valid
		errKind HistoryErrorKind
	}{
		{"empty is not set", HistoryConfig{}, want{}, "", 0},
		{"all", HistoryConfig{History: HistoryAll}, want{}, "", 0},
		{"window", HistoryConfig{History: HistoryWindow}, want{}, "", 0},
		{"limited age only", HistoryConfig{History: HistoryLimited, MaxAge: "168h"}, want{age: 168 * time.Hour}, "", 0},
		{"60m is 1h", HistoryConfig{History: HistoryLimited, MaxAge: "60m"}, want{age: time.Hour}, "", 0},
		{"1h", HistoryConfig{History: HistoryLimited, MaxAge: "1h"}, want{age: time.Hour}, "", 0},
		{"limited bytes only", HistoryConfig{History: HistoryLimited, MaxBytes: "500GiB"}, want{bytes: 500 * gib}, "", 0},
		{"limited both", HistoryConfig{History: HistoryLimited, MaxAge: "24h", MaxBytes: "1GiB"}, want{24 * time.Hour, gib}, "", 0},
		{"age 0 with bytes", HistoryConfig{History: HistoryLimited, MaxAge: "0", MaxBytes: "1GiB"}, want{bytes: gib}, "", 0},
		{"zero duration with bytes", HistoryConfig{History: HistoryLimited, MaxAge: "0s", MaxBytes: "1GiB"}, want{bytes: gib}, "", 0},
		{"bytes 0 with age", HistoryConfig{History: HistoryLimited, MaxAge: "1h", MaxBytes: "0"}, want{age: time.Hour}, "", 0},

		{"unknown mode", HistoryConfig{History: "forever"}, want{}, "store.history", HistoryInvalid},
		{"limited needs a limit", HistoryConfig{History: HistoryLimited}, want{}, "store.history", HistoryRequired},
		{"limited with both zero", HistoryConfig{History: HistoryLimited, MaxAge: "0", MaxBytes: "0"}, want{}, "store.history", HistoryRequired},
		{"limited with zero age only", HistoryConfig{History: HistoryLimited, MaxAge: "0s"}, want{}, "store.history", HistoryRequired},
		{"age with all", HistoryConfig{History: HistoryAll, MaxAge: "1h"}, want{}, "store.history_max_age", HistoryNotApplicable},
		{"bytes with all", HistoryConfig{History: HistoryAll, MaxBytes: "1GiB"}, want{}, "store.history_max_bytes", HistoryNotApplicable},
		{"age with window", HistoryConfig{History: HistoryWindow, MaxAge: "1h"}, want{}, "store.history_max_age", HistoryNotApplicable},
		{"bytes with window", HistoryConfig{History: HistoryWindow, MaxBytes: "1GiB"}, want{}, "store.history_max_bytes", HistoryNotApplicable},
		{"age with empty mode", HistoryConfig{MaxAge: "1h"}, want{}, "store.history_max_age", HistoryNotApplicable},
		{"bytes with empty mode", HistoryConfig{MaxBytes: "1GiB"}, want{}, "store.history_max_bytes", HistoryNotApplicable},
		{"zero age with all is no limit", HistoryConfig{History: HistoryAll, MaxAge: "0"}, want{}, "", 0},
		{"zero duration with window", HistoryConfig{History: HistoryWindow, MaxAge: "0s"}, want{}, "", 0},
		{"zero bytes with all", HistoryConfig{History: HistoryAll, MaxBytes: "0"}, want{}, "", 0},
		{"zero bytes with window", HistoryConfig{History: HistoryWindow, MaxBytes: "0B"}, want{}, "", 0},
		{"both zero with empty mode", HistoryConfig{MaxAge: "0", MaxBytes: "0"}, want{}, "", 0},
		{"zero age, real bytes, all", HistoryConfig{History: HistoryAll, MaxAge: "0", MaxBytes: "1GiB"}, want{}, "store.history_max_bytes", HistoryNotApplicable},
		{"real age, zero bytes, window", HistoryConfig{History: HistoryWindow, MaxAge: "1h", MaxBytes: "0"}, want{}, "store.history_max_age", HistoryNotApplicable},
		{"garbage age with all", HistoryConfig{History: HistoryAll, MaxAge: "a week"}, want{}, "store.history_max_age", HistoryInvalid},
		{"negative age with window", HistoryConfig{History: HistoryWindow, MaxAge: "-1h"}, want{}, "store.history_max_age", HistoryInvalid},
		{"garbage size with empty mode", HistoryConfig{MaxBytes: "lots"}, want{}, "store.history_max_bytes", HistoryInvalid},
		{"negative age", HistoryConfig{History: HistoryLimited, MaxAge: "-1h", MaxBytes: "1GiB"}, want{}, "store.history_max_age", HistoryInvalid},
		{"garbage age", HistoryConfig{History: HistoryLimited, MaxAge: "a week"}, want{}, "store.history_max_age", HistoryInvalid},
		{"age without unit", HistoryConfig{History: HistoryLimited, MaxAge: "5"}, want{}, "store.history_max_age", HistoryInvalid},
		{"garbage size", HistoryConfig{History: HistoryLimited, MaxBytes: "lots"}, want{}, "store.history_max_bytes", HistoryInvalid},
		{"size without unit", HistoryConfig{History: HistoryLimited, MaxBytes: "10"}, want{}, "store.history_max_bytes", HistoryInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseHistory("store.", tc.in)
			if tc.errKey != "" {
				var he *HistoryError
				if !errors.As(err, &he) {
					t.Fatalf("err = %v, want a *HistoryError", err)
				}
				if he.Key != tc.errKey || he.Kind != tc.errKind {
					t.Errorf("error key/kind = %q/%d, want %q/%d", he.Key, he.Kind, tc.errKey, tc.errKind)
				}
				if !strings.Contains(err.Error(), tc.errKey) {
					t.Errorf("message %q does not name %q", err, tc.errKey)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if got.MaxAgeDuration != tc.want.age || got.MaxBytesValue != tc.want.bytes {
				t.Errorf("parsed = %v / %d, want %v / %d", got.MaxAgeDuration, got.MaxBytesValue, tc.want.age, tc.want.bytes)
			}
			if got.History != tc.in.History || got.MaxAge != tc.in.MaxAge || got.MaxBytes != tc.in.MaxBytes {
				t.Errorf("strings changed: %+v from %+v", got, tc.in)
			}
		})
	}
}

// The prefix is what a message puts before the key, so a channel config can
// name its own keys.
func TestParseHistoryPrefix(t *testing.T) {
	_, err := ParseHistory("", HistoryConfig{History: HistoryLimited})
	var he *HistoryError
	if !errors.As(err, &he) || he.Key != "history" {
		t.Fatalf("err = %v, want key %q", err, "history")
	}
	if want := "history: limited needs history_max_age or history_max_bytes"; err.Error() != want {
		t.Errorf("message = %q, want %q", err, want)
	}
}

func TestStoreHistoryLoad(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		want    HistoryConfig
		wantErr string // key the error names, or ""
	}{
		{"unset is all", "store:\n  data_dir: ./d\n", HistoryConfig{History: HistoryAll}, ""},
		{"no store section", "", HistoryConfig{History: HistoryAll}, ""},
		{"window", "store:\n  history: window\n", HistoryConfig{History: HistoryWindow}, ""},
		{"limited", "store:\n  history: limited\n  history_max_age: 168h\n  history_max_bytes: 500GiB\n",
			HistoryConfig{History: HistoryLimited, MaxAge: "168h", MaxBytes: "500GiB", MaxAgeDuration: 168 * time.Hour, MaxBytesValue: 500 << 30}, ""},
		{"limited without a limit", "store:\n  history: limited\n", HistoryConfig{}, "store.history"},
		{"limit without limited", "store:\n  history_max_age: 1h\n", HistoryConfig{}, "store.history_max_age"},
		{"bad size", "store:\n  history: limited\n  history_max_bytes: lots\n", HistoryConfig{}, "store.history_max_bytes"},
		{"bad mode", "store:\n  history: sometimes\n", HistoryConfig{}, "store.history"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(p)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one naming %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.Store.HistoryConfig != tc.want {
				t.Errorf("history = %+v, want %+v", cfg.Store.HistoryConfig, tc.want)
			}
		})
	}
}
