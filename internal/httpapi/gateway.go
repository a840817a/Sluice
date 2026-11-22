package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/store"
)

// GatewayOptions carries what the caller of NewGateway supplies beyond the
// config.
type GatewayOptions struct {
	// UI is the embedded web UI the router serves; main passes the real
	// handlers, and a nil member degrades to a "not loaded" placeholder.
	UI UI
	// OnVODReady, if set, is installed with Manager.SetOnVODReady before any
	// channel starts.
	OnVODReady func(channelID string)
}

// Gateway is the fully composed gateway: manager, channel store and the
// router that serves them, with every cross-component callback already wired.
//
// It exists so that composition is testable. main() adds only what a test
// cannot meaningfully assert on — flag parsing, logging, TLS selection,
// ListenAndServe and shutdown — so anything that can silently go missing
// lives here instead.
type Gateway struct {
	Manager *ch.Manager
	Store   *ch.Store
	// Handler is the router; main wraps it in an *http.Server.
	Handler http.Handler
}

// NewGateway builds the gateway from cfg: it opens the channel store, wires the
// manager to it, starts every enabled stored channel, and builds the router
// with opts.UI.
//
// ctx governs the channels started here and the admin server's restarts; it
// outlives NewGateway. Cancelling it stops ingest, so callers that keep serving
// must keep it alive for the process lifetime.
func NewGateway(ctx context.Context, cfg config.Config, opts GatewayOptions) (*Gateway, error) {
	// --- Data directory ---
	//
	// Before anything opens it. A data directory the process cannot write is a
	// deployment mistake that nothing downstream reports in time: the channel
	// store only reads at startup, /healthz never touches the directory, and a
	// container therefore reaches "healthy" and fails on the first segment
	// write instead — with an error that names a path deep inside the store
	// rather than the mount that caused it. Refusing here trades a running but
	// useless gateway for a startup failure that says what is wrong.
	if err := store.CheckWritable(cfg.Store.DataDir); err != nil {
		return nil, err
	}

	// --- Channel store (channels.json) ---
	storePath := filepath.Join(cfg.Store.DataDir, "channels.json")
	chStore, err := ch.NewStore(storePath)
	if err != nil {
		return nil, fmt.Errorf("channel store init: %w", err)
	}

	// --- Channel manager ---
	manager := ch.NewManager(cfg, chStore)
	if opts.OnVODReady != nil {
		manager.SetOnVODReady(opts.OnVODReady)
	}
	srv := NewServer(cfg, manager)
	// Before any channel starts: clear the temp files and settle the state of
	// the Exports a crash or a stop interrupted. A failure here is not worth
	// refusing to start for; it is logged and the Exports it concerns stay
	// as they were.
	if err := manager.RecoverExports(); err != nil {
		slog.Warn("recovering interrupted exports", "err", err)
	}
	manager.StartEnabled(ctx)

	// --- HTTP routing ---
	adminSrv := NewAdminServer(ctx, manager)
	handler := NewRouter(cfg, srv, adminSrv, opts.UI)

	return &Gateway{
		Manager: manager,
		Store:   chStore,
		Handler: handler,
	}, nil
}
