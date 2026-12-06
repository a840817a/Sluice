package dashingest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/progress"
)

// TestStopDuringPollRecordsNoSourceError pins that stopping a channel while an
// MPD poll is in flight leaves no source error. The cancelled fetch fails with
// "context canceled", and recording that as the origin failing showed a
// healthy origin as degraded; the HLS watcher already skipped it.
func TestStopDuringPollRecordsNoSourceError(t *testing.T) {
	var requests atomic.Int32
	inFlight := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.mpd", func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/dash+xml")
			fmt.Fprint(w, endOfStreamMPD("dynamic"))
			return
		}
		// Every later poll hangs until the watcher gives up on it.
		select {
		case inFlight <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	w := newEndOfStreamWatcher(t, srv.URL+"/manifest.mpd")
	prog := progress.New()
	w.SetProgress(prog)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	select {
	case <-inFlight:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("no second MPD poll reached the origin")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	if se := prog.Snapshot().SourceError; se != nil {
		t.Errorf("source error after stop = %+v, want none", *se)
	}
}
