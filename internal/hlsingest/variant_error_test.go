package hlsingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/progress"
	"github.com/a840817a/sluice/internal/queue"
)

// TestSourceErrorSurvivesHealthyVariant: one rendition's playlist keeps
// failing while another keeps polling fine. The operator's source error must
// stay up for as long as the rendition is down; a healthy variant's poll must
// not wipe it.
func TestSourceErrorSurvivesHealthyVariant(t *testing.T) {
	var bFails atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=1280000\na.m3u8\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=640000\nb.m3u8\n"))
	})
	mux.HandleFunc("/a.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\na0.ts\n"))
	})
	mux.HandleFunc("/b.m3u8", func(w http.ResponseWriter, r *http.Request) {
		if bFails.Load() {
			// Slow failure, so B's error lands well after A's next success.
			time.Sleep(200 * time.Millisecond)
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\nb0.ts\n"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	w := NewWatcher(config.Config{Store: config.StoreConfig{DataDir: t.TempDir()}},
		"ch1", srv.URL+"/master.m3u8", nil, "",
		index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}), queue.NewBroker(64))
	prog := progress.New()
	w.SetProgress(prog)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()

	// Let both variants complete a first successful poll, then break B.
	time.Sleep(300 * time.Millisecond)
	bFails.Store(true)

	// Wait until B's failure has been reported at least once.
	deadline := time.Now().Add(5 * time.Second)
	for prog.Snapshot().SourceError == nil {
		if time.Now().After(deadline) {
			t.Fatal("source error never set although variant b fails")
		}
		time.Sleep(time.Millisecond)
	}

	// B keeps failing across several of its poll cycles; A keeps succeeding.
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		if prog.Snapshot().SourceError == nil {
			t.Fatal("source error cleared while variant b is still failing (variant a's successful poll wiped it)")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
