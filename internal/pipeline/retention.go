package pipeline

import (
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
)

// Retention returns what a live index for a channel under cfg keeps.
//
// History all (or unset) keeps every segment, and outranks the window and the
// cleanup mode: a channel that will finish as VOD must not shed the history
// it is about to serve. So does limited for now: nothing trims it yet. Only
// window bounds the index to the configured window, and it reports what
// leaves it for deletion only under cleanup on_expire.
func Retention(cfg config.Config) index.Retention {
	if cfg.Store.History != config.HistoryWindow {
		return index.Retention{}
	}
	return index.Retention{
		Bounded:       true,
		Window:        index.Window{Depth: cfg.Window.Depth, SafeEdge: cfg.Window.SafeEdgeBuffer},
		DeleteExpired: cfg.Store.Cleanup == config.CleanupOnExpire,
	}
}
