package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/go-chi/chi/v5"
)

// These helpers build an AdminServer by hand and call its handlers without
// the router. Only config_coordination, restore_live and vod_retry still use
// them; W10b deletes them with the last of those.

// newTestAdminServer creates an AdminServer backed by a temp-file store and
// an empty Manager. No channels are pre-loaded.
func newTestAdminServer(t *testing.T) *AdminServer {
	t.Helper()
	admin, _ := newTestAdminServerIn(t)
	return admin
}

// newTestAdminServerIn is newTestAdminServer plus the data directory it was
// given, for tests that assert on what the handlers did or did not touch there.
func newTestAdminServerIn(t *testing.T) (*AdminServer, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := ch.NewStore(filepath.Join(dir, "channels.json"))
	if err != nil {
		t.Fatalf("store init: %v", err)
	}
	mgr := ch.NewManager(config.Config{
		Store: config.StoreConfig{DataDir: dir},
	}, store)
	admin := NewAdminServer(context.Background(), mgr)
	adminStores.Store(admin, store)
	managerStores.Store(mgr, store)
	return admin, dir
}

// adminStores maps each test admin server to the channel store its manager
// was built over, for tests that seed or inspect the configuration on disk
// directly — as an operator editing channels.json, or a previous run, would
// have left it.
var adminStores sync.Map

// storeOf returns the channel store behind a test admin server.
func storeOf(t *testing.T, admin *AdminServer) *ch.Store {
	t.Helper()
	st, ok := adminStores.Load(admin)
	if !ok {
		t.Fatal("admin server was not built by newTestAdminServerIn")
	}
	return st.(*ch.Store)
}

// adminCall runs one named handler. adminExec dispatches on the HTTP method and
// therefore only reaches the four handlers in its switch; anything else — the
// transition and restore endpoints among them — has to be called directly.
func adminCall(handler http.HandlerFunc, method, path string, routeParams map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if len(routeParams) > 0 {
		rctx := chi.NewRouteContext()
		for k, v := range routeParams {
			rctx.URLParams.Add(k, v)
		}
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	}
	w := httptest.NewRecorder()
	handler(w, req)
	return w
}

func adminExec(admin *AdminServer, method, path string, body interface{}, routeParams map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")

	if len(routeParams) > 0 {
		rctx := chi.NewRouteContext()
		for k, v := range routeParams {
			rctx.URLParams.Add(k, v)
		}
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	}

	w := httptest.NewRecorder()
	switch method {
	case http.MethodPost:
		admin.handleCreateChannel(w, req)
	case http.MethodPut:
		admin.handleUpdateChannel(w, req)
	case http.MethodDelete:
		admin.handleDeleteChannel(w, req)
	case http.MethodGet:
		admin.handleChannelStatus(w, req)
	}
	return w
}

// withParams injects chi URL params so chi.URLParam works without a full router.
func withParams(req *http.Request, params map[string]string) *http.Request {
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func executeRequest(handler http.HandlerFunc, method, path string, routeParams map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if len(routeParams) > 0 {
		req = withParams(req, routeParams)
	}
	w := httptest.NewRecorder()
	handler(w, req)
	return w
}

// periodRouter serves the gateway's public routes for a manager.
func periodRouter(t *testing.T, cfg config.Config, mgr *ch.Manager) http.Handler {
	t.Helper()
	return NewRouter(cfg, NewServer(cfg, mgr), NewAdminServer(context.Background(), mgr), UI{})
}

func get(t *testing.T, h http.Handler, path string) (int, []byte) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	body, _ := io.ReadAll(rec.Body)
	return rec.Code, body
}
