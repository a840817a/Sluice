package httpapi

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
)

// newTestManager returns a Manager over an empty channel store of its own.
func newTestManager(t testing.TB, cfg config.Config) *ch.Manager {
	t.Helper()
	st, err := ch.NewStore(filepath.Join(t.TempDir(), "channels.json"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := ch.NewManager(cfg, st)
	managerStores.Store(mgr, st)
	return mgr
}

// managerStores maps each test manager to the channel store it was built
// over, so createChannel can seed a VOD channel the way a previous run would
// have left it.
var managerStores sync.Map

// createChannel creates and starts a channel, and returns its runtime. Create
// makes every new channel live, so a VOD channel (cfg.IsVOD) is written to the
// store and started from there, as the fixture's withStoredChannel does.
func createChannel(mgr *ch.Manager, ctx context.Context, id string, cfg ch.Config) (*ch.Runtime, error) {
	if !cfg.IsVOD {
		if err := mgr.Create(ctx, id, cfg); err != nil {
			return nil, err
		}
		return mgr.Get(id), nil
	}
	st, ok := managerStores.Load(mgr)
	if !ok {
		return nil, fmt.Errorf("manager was not built by newTestManager or newTestAdminServerIn")
	}
	if err := st.(*ch.Store).Put(id, cfg); err != nil {
		return nil, err
	}
	if err := mgr.Restart(ctx, id); err != nil {
		return nil, err
	}
	return mgr.Get(id), nil
}
