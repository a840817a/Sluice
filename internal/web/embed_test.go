package web

import (
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlayerLoadsEmbeddedPageScript(t *testing.T) {
	page := httptest.NewRecorder()
	PlayerHandler().ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/player/example", nil))
	if page.Code != http.StatusOK {
		t.Fatalf("player status = %d", page.Code)
	}
	const pagePath = "/player-assets/player/page.js"
	if !strings.Contains(page.Body.String(), `src="`+pagePath+`"`) {
		t.Fatal("player does not load the page script")
	}
	servedModule := func(path string) string {
		t.Helper()
		asset := httptest.NewRecorder()
		PlayerAssetsHandler().ServeHTTP(asset, httptest.NewRequest(http.MethodGet, path, nil))
		if asset.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, asset.Code)
		}
		mediaType, _, err := mime.ParseMediaType(asset.Header().Get("Content-Type"))
		if err != nil || (mediaType != "text/javascript" && mediaType != "application/javascript") {
			t.Fatalf("%s cannot be imported: Content-Type = %q", path, asset.Header().Get("Content-Type"))
		}
		return asset.Body.String()
	}
	if !strings.Contains(servedModule(pagePath), "from './playback.mjs'") {
		t.Fatal("page script does not import the playback module")
	}
	if !strings.Contains(servedModule("/player-assets/player/playback.mjs"), "export function createPlayback") {
		t.Fatal("embedded asset does not contain the playback module")
	}
}

func TestAdminServesCardViewModule(t *testing.T) {
	const assetPath = "/admin/js/card-view.mjs"
	asset := httptest.NewRecorder()
	AdminHandler().ServeHTTP(asset, httptest.NewRequest(http.MethodGet, assetPath, nil))
	if asset.Code != http.StatusOK {
		t.Fatalf("card view module status = %d", asset.Code)
	}
	mediaType, _, err := mime.ParseMediaType(asset.Header().Get("Content-Type"))
	if err != nil || (mediaType != "text/javascript" && mediaType != "application/javascript") {
		t.Fatalf("card view module cannot be imported: Content-Type = %q", asset.Header().Get("Content-Type"))
	}
	if !strings.Contains(asset.Body.String(), "export function cardView") {
		t.Fatal("embedded asset does not contain the card view module")
	}
}
