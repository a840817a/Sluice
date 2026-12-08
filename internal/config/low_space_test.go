package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A size is text, so that a bare 0 and "0" decode the same way, and a typo
// fails to load rather than meaning "off" or the default.
func TestStoreLowSpace(t *testing.T) {
	const gib = uint64(1) << 30
	cases := []struct {
		name       string
		yaml       string
		warn, stop uint64
		wantErr    string // prefix of the error, or ""
	}{
		{"unset gives the defaults", "store:\n  data_dir: ./d\n", 10 * gib, 2 * gib, ""},
		{"no store section", "", 10 * gib, 2 * gib, ""},
		{"sizes", "store:\n  low_space:\n    warn: 20GiB\n    stop: 512MiB\n", 20 * gib, 512 << 20, ""},
		{"every unit", "store:\n  low_space:\n    warn: 3TiB\n    stop: 5B\n", 3 << 40, 5, ""},
		{"KiB", "store:\n  low_space:\n    warn: 4KiB\n    stop: 1024B\n", 4096, 1024, ""},
		{"bare 0 turns a level off", "store:\n  low_space:\n    warn: 0\n    stop: 0\n", 0, 0, ""},
		{"quoted 0 turns a level off", "store:\n  low_space:\n    warn: \"0\"\n    stop: \"0\"\n", 0, 0, ""},
		{"stop off, warn kept", "store:\n  low_space:\n    stop: 0\n", 10 * gib, 0, ""},
		{"warn off, stop kept", "store:\n  low_space:\n    warn: 0\n", 0, 2 * gib, ""},
		{"warn alone below the default stop is refused", "store:\n  low_space:\n    warn: 1GiB\n", 0, 0, "store.low_space.warn (1GiB) must be larger than store.low_space.stop (2GiB)"},
		{"garbage warn", "store:\n  low_space:\n    warn: lots\n", 0, 0, "store.low_space.warn: "},
		{"garbage stop", "store:\n  low_space:\n    stop: lots\n", 0, 0, "store.low_space.stop: "},
		{"no unit", "store:\n  low_space:\n    warn: 10\n", 0, 0, "store.low_space.warn: "},
		{"lower case unit", "store:\n  low_space:\n    warn: 10gib\n", 0, 0, "store.low_space.warn: "},
		{"decimal", "store:\n  low_space:\n    stop: 1.5GiB\n", 0, 0, "store.low_space.stop: "},
		{"negative", "store:\n  low_space:\n    stop: -1GiB\n", 0, 0, "store.low_space.stop: "},
		{"space before the unit", "store:\n  low_space:\n    stop: \"1 GiB\"\n", 0, 0, "store.low_space.stop: "},
		{"overflow", "store:\n  low_space:\n    warn: 99999999999TiB\n", 0, 0, "store.low_space.warn: "},
		{"warn equal to stop", "store:\n  low_space:\n    warn: 3GiB\n    stop: 3GiB\n", 0, 0, "store.low_space.warn (3GiB) must be larger than store.low_space.stop (3GiB)"},
		{"warn below stop", "store:\n  low_space:\n    warn: 1GiB\n    stop: 3GiB\n", 0, 0, "store.low_space.warn (1GiB) must be larger than store.low_space.stop (3GiB)"},
		{"warn below stop is fine when one is off", "store:\n  low_space:\n    warn: 1GiB\n    stop: 0\n", gib, 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(p)
			if tc.wantErr != "" {
				if err == nil || !strings.HasPrefix(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one starting %q", err, tc.wantErr)
				}
				if strings.Contains(tc.wantErr, "must be larger") && !(strings.Contains(err.Error(), "store.low_space.warn") && strings.Contains(err.Error(), "store.low_space.stop")) {
					t.Fatalf("err = %v, want both keys named", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if got := cfg.Store.LowSpace; got.WarnBytes != tc.warn || got.StopBytes != tc.stop {
				t.Errorf("bytes = warn %d stop %d, want warn %d stop %d", got.WarnBytes, got.StopBytes, tc.warn, tc.stop)
			}
		})
	}
}

// The example file must load and say what the defaults say.
func TestExampleConfigLowSpace(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.yaml.example"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.Store.LowSpace; got.WarnBytes != 10<<30 || got.StopBytes != 2<<30 {
		t.Errorf("example low_space = %d / %d, want 10GiB / 2GiB", got.WarnBytes, got.StopBytes)
	}
}
