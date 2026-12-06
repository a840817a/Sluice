package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A misspelt store.cleanup used to load as "disabled", because only
// "on_expire" was ever compared against: an operator who wrote "on-expire"
// kept every segment and was told nothing. It must fail to load instead.
func TestStoreCleanupIsValidated(t *testing.T) {
	cases := []struct {
		yaml    string
		want    CleanupMode
		wantErr bool
	}{
		{"store:\n  data_dir: ./d\n", CleanupDisabled, false},
		{"store:\n  cleanup: disabled\n", CleanupDisabled, false},
		{"store:\n  cleanup: on_expire\n", CleanupOnExpire, false},
		{"store:\n  cleanup: on-expire\n", "", true},
		{"store:\n  cleanup: OnExpire\n", "", true},
	}
	for _, tc := range cases {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte(tc.yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), "store.cleanup") {
				t.Errorf("%q: err = %v, want a store.cleanup error", tc.yaml, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: load: %v", tc.yaml, err)
			continue
		}
		if cfg.Store.Cleanup != tc.want {
			t.Errorf("%q: cleanup = %q, want %q", tc.yaml, cfg.Store.Cleanup, tc.want)
		}
	}
}
