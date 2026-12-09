package pipeline

import (
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
)

// Each history mode maps to one retention: everything but window keeps every
// segment, limited in an index that something outside cuts (Trims), and window
// is bounded to the configured window and deletes what leaves it only under
// on_expire.
func TestRetentionByHistory(t *testing.T) {
	window := index.Window{Depth: 90 * time.Second, SafeEdge: 3 * time.Second}
	cfg := func(h config.HistoryMode, cleanup config.CleanupMode) config.Config {
		c := config.Config{Window: config.WindowConfig{Depth: window.Depth, SafeEdgeBuffer: window.SafeEdge}}
		c.Store.History, c.Store.Cleanup = h, cleanup
		return c
	}
	for _, tc := range []struct {
		name string
		cfg  config.Config
		want index.Retention
	}{
		{"unset keeps all", cfg("", config.CleanupOnExpire), index.Retention{}},
		{"all keeps all", cfg(config.HistoryAll, config.CleanupOnExpire), index.Retention{}},
		{"limited trims", cfg(config.HistoryLimited, config.CleanupOnExpire), index.Retention{Trims: true}},
		{"limited trims whatever the cleanup", cfg(config.HistoryLimited, config.CleanupDisabled), index.Retention{Trims: true}},
		{"window bounds", cfg(config.HistoryWindow, config.CleanupDisabled), index.Retention{Bounded: true, Window: window}},
		{"window on_expire deletes", cfg(config.HistoryWindow, config.CleanupOnExpire),
			index.Retention{Bounded: true, Window: window, DeleteExpired: true}},
	} {
		if got := Retention(tc.cfg); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
