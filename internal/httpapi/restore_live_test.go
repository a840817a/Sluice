package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

// deadVODChannel is a channel already marked VOD, pointing at a port nothing
// listens on: restoring it starts live ingest that fails and retries, which is
// all this test needs the runtime to do.
func deadVODChannel() ch.Config {
	return ch.Config{
		SourceURL:  "http://127.0.0.1:1/index.m3u8",
		SourceType: ch.SourceHLS,
		Enabled:    true,
		IsVOD:      true,
	}
}

const restorePath = "/admin/api/channels/ch/restore-to-live"

func TestRestoreToLiveUnknownChannelIs404(t *testing.T) {
	f := newFixture(t)
	if got := f.admin(http.MethodPost, "/admin/api/channels/nosuch/restore-to-live", nil).Code; got != http.StatusNotFound {
		t.Errorf("status = %d for an unknown channel, want 404", got)
	}
}

func TestRestoreToLiveLiveChannelIs409(t *testing.T) {
	cfg := deadVODChannel()
	cfg.IsVOD = false
	f := newFixture(t, withStoredChannel("ch", cfg))
	w := f.admin(http.MethodPost, restorePath, nil)
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d for a channel that is already live, want 409", w.Code)
	}
	if body := w.Body.String(); !strings.Contains(body, `"code":"wrong_mode"`) {
		t.Errorf("body = %q, want code wrong_mode", body)
	}
}

// TestRestoreToLiveClearsIsVOD is the success path: the response is only worth
// anything if the stored flag actually changed, since that flag is what makes
// the next gateway start skip ingest entirely.
func TestRestoreToLiveClearsIsVOD(t *testing.T) {
	f := newFixture(t, withStoredChannel("ch", deadVODChannel()))

	if got := f.admin(http.MethodPost, restorePath, nil).Code; got != http.StatusOK {
		t.Fatalf("status = %d, want 200", got)
	}

	saved, ok := f.store.Get("ch")
	if !ok {
		t.Fatal("channel disappeared from the store")
	}
	if saved.IsVOD {
		t.Error("is_vod is still set after a 200 response")
	}
	if mode := f.status("ch").Mode; mode != ch.ModeLive.String() {
		t.Errorf("channel is in mode %q after a restore, want live", mode)
	}
}

// TestRestoreToLiveOutlivesTheRequest pins which context the restored channel
// is started with. A channel outlives the HTTP response that asked for it, so
// starting it from the request's context kills its ingest the moment the
// handler returns — the restore appears to succeed and the channel silently
// fetches nothing.
//
// The request context here is cancelled before the handler runs, which is the
// worst case of the same mistake: with r.Context() the watcher never issues a
// single request, so the origin's hit count stays where it was.
func TestRestoreToLiveOutlivesTheRequest(t *testing.T) {
	var hits int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n"+
			"#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:4.000,\nseg0.ts\n")
	}))
	defer origin.Close()

	f := newFixture(t, withStoredChannel("ch", ch.Config{
		SourceURL:  origin.URL + "/index.m3u8",
		SourceType: ch.SourceHLS,
		Enabled:    true,
		IsVOD:      true,
	}))

	// A VOD channel runs no ingest, so nothing has been fetched yet.
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("origin was hit %d times before the restore", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, restorePath, nil).WithContext(ctx)
	req.SetBasicAuth(testAdminUser, testAdminPass)
	if got := f.do(req).Code; got != http.StatusOK {
		t.Fatalf("status = %d, want 200", got)
	}

	waitFor(t, "the restored channel to fetch its playlist (its ingest may be bound to the request context)", func() bool { return atomic.LoadInt32(&hits) > 0 })
}
