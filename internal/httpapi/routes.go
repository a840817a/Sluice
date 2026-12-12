package httpapi

import (
	"net/http"

	"github.com/a840817a/sluice/internal/config"
	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// UI carries the embedded static-asset handlers the gateway serves its admin
// page and standalone player from.
//
// It is a parameter rather than package state because internal/web used to
// reach up into this package and assign three globals, which both inverted the
// dependency (a leaf asset package importing the router) and created an
// unenforceable ordering contract: web.Register() had to run before NewRouter,
// and nothing failed if it did not. Passing them in makes the compiler the
// enforcement.
//
// A nil member falls back to a "not loaded" placeholder, which is what the
// tests in this package exercise.
type UI struct {
	Admin        http.Handler
	Player       http.Handler
	PlayerAssets http.Handler
}

// notLoaded is the placeholder used for a UI handler that was not supplied.
func notLoaded(msg string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, msg, http.StatusNotFound)
	}
}

func orPlaceholder(h http.Handler, msg string) http.HandlerFunc {
	if h == nil {
		return notLoaded(msg)
	}
	return h.ServeHTTP
}

// NewRouter builds and returns the chi router with all routes attached.
// License proxies are created per-request from each channel's stored config.
func NewRouter(
	cfg config.Config,
	srv *Server,
	admin *AdminServer,
	ui UI,
) http.Handler {
	serveAdminUI := orPlaceholder(ui.Admin, "admin UI not loaded")
	servePlayerUI := orPlaceholder(ui.Player, "player UI not loaded")
	servePlayerAssets := orPlaceholder(ui.PlayerAssets, "player assets not loaded")

	r := chi.NewRouter()
	r.Use(recoveryMiddleware)
	r.Use(loggingMiddleware)

	// Root landing page
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(rootHTML))
	})

	// Health check
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})

	// Prometheus metrics (unauthenticated; scope to internal network via firewall)
	r.Get("/metrics", promhttp.Handler().ServeHTTP)

	// --- Public DASH endpoints + standalone player (CORS enabled) ---
	r.Group(func(r chi.Router) {
		r.Use(corsMiddleware)
		// Standalone player — no auth, safe to share
		r.Get("/player/{channelID}", servePlayerUI)
		r.Get("/player-assets/*", servePlayerAssets)
		r.Get("/v1/channels/{channelID}/manifest.mpd", srv.handleManifest)
		// HLS output. A channel serves whichever of these matches its source:
		// DASH sources serve manifest.mpd, HLS sources serve master.m3u8, and
		// an fMP4 source can serve both from the same segments on disk.
		r.Get("/v1/channels/{channelID}/master.m3u8", srv.handleMasterPlaylist)
		//
		// A representation's segment carries its suffix inside the parameter
		// and the handler strips it: chi ends a "{repID}.m3u8" parameter at
		// the first ".", so an ID like "mp4a.40.2" never matched.
		r.Get("/v1/channels/{channelID}/media/{playlist}", srv.handleMediaPlaylist)
		// AES-128 key proxy for HLS channels kept in passthrough mode.
		r.Get("/v1/channels/{channelID}/key/{keyID}", srv.handleKeyProxy)
		r.Get("/v1/channels/{channelID}/health", srv.handleChannelHealth)
		// Segment and init URLs name their period (ADR-0005).
		r.Get("/v1/channels/{channelID}/segments/{periodID}/{repID}/{segFile}", srv.handleSegment)
		r.Get("/v1/channels/{channelID}/init/{periodID}/{initFile}", srv.handleInit)
		// Per-channel license proxies (OPTIONS preflight also handled by corsMiddleware)
		r.Post("/v1/channels/{channelID}/license/playready", srv.handleLicense("playready"))
		r.Post("/v1/channels/{channelID}/license/widevine", srv.handleLicense("widevine"))
		r.Options("/v1/channels/{channelID}/license/playready", func(w http.ResponseWriter, r *http.Request) {})
		r.Options("/v1/channels/{channelID}/license/widevine", func(w http.ResponseWriter, r *http.Request) {})
	})

	// --- Admin login: reachable without a session ---
	auth := newAdminAuth(cfg.Admin.Username, cfg.Admin.Password)
	r.Get("/admin/login", auth.handleLoginPage)
	r.Post("/admin/login", auth.handleLogin)
	r.Post("/admin/logout", auth.handleLogout)
	// The login page's stylesheet.
	r.Get("/admin/admin.css", serveAdminUI)

	// --- Admin UI + API (session cookie or Basic Auth) ---
	r.Group(func(r chi.Router) {
		r.Use(auth.middleware)

		// Admin SPA
		r.Get("/admin", http.RedirectHandler("/admin/", http.StatusMovedPermanently).ServeHTTP)
		r.Get("/admin/*", serveAdminUI)

		// Admin REST API
		r.Get("/admin/api/channels", admin.handleListChannels)
		r.Post("/admin/api/channels", admin.handleCreateChannel)
		r.Put("/admin/api/channels/{channelID}", admin.handleUpdateChannel)
		r.Delete("/admin/api/channels/{channelID}", admin.handleDeleteChannel)
		r.Get("/admin/api/channels/{channelID}/status", admin.handleChannelStatus)
		r.Post("/admin/api/channels/{channelID}/restart", admin.handleRestartChannel)
		r.Post("/admin/api/channels/{channelID}/stop", admin.handleStopChannel)
		r.Post("/admin/api/channels/{channelID}/keys", admin.handleAddKeys)
		r.Post("/admin/api/channels/{channelID}/transition-to-vod", admin.handleTransitionToVOD)
		r.Post("/admin/api/channels/{channelID}/restore-to-live", admin.handleRestoreToLive)

		r.Get("/admin/api/disk", admin.handleDisk)

		// Export: package a VOD channel into one MP4.
		r.Post("/admin/api/channels/{channelID}/exports/preflight", admin.handleExportPreflight)
		r.Post("/admin/api/channels/{channelID}/exports", admin.handleStartExport)
		r.Get("/admin/api/exports", admin.handleListExports)
		r.Get("/admin/api/exports/{exportID}", admin.handleGetExport)
		r.Post("/admin/api/exports/{exportID}/cancel", admin.handleCancelExport)
		r.Delete("/admin/api/exports/{exportID}", admin.handleDeleteExport)
		r.Get("/admin/api/exports/{exportID}/file", admin.handleExportFile)
	})

	return r
}
