package channel

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// fetchAll stores every task it is given with no source to discover them,
// and returns only once they are all on disk and the pool and processor it
// started have exited. A context that ended first makes it return false.
func TestFetchAllStoresWithoutASource(t *testing.T) {
	const segs = 3
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/seg%d.ts", &n); err != nil {
			http.NotFound(w, r)
			return
		}
		// Slow enough that the pool is still fetching once every task is
		// pushed: stopping it then, before the queue is idle, abandons them.
		select {
		case <-time.After(50 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Write(tsSegmentBytes(n))
	}))
	t.Cleanup(srv.Close)

	gwCfg := configForTest(t)
	cfg := Config{SourceURL: srv.URL + "/index.m3u8", SourceType: SourceHLS}
	newStore := func() fetchStore {
		ci := index.NewChannelIndex(publishPolicy(cfg), index.Retention{})
		return newFetchStore(channelGatewayConfig(gwCfg, cfg), "c", ci, fetch.NewAtomicHeaders(nil))
	}
	loc := store.RepLocation{DataDir: gwCfg.Store.DataDir, ChannelID: "c", PeriodID: "0", MediaType: index.MediaVideo, ASID: "0", RepID: "v0"}
	var tasks []*queue.SegmentTask
	for n := range segs {
		tasks = append(tasks, &queue.SegmentTask{
			ChannelID: "c", PeriodID: loc.PeriodID, ASID: loc.ASID, RepID: loc.RepID, MediaType: loc.MediaType,
			SegNo: uint64(n), URL: fmt.Sprintf("%s/seg%d.ts", srv.URL, n), Format: queue.FormatTS,
			Duration: 4, Timescale: 1,
		})
	}
	joined := func(wg *sync.WaitGroup) {
		t.Helper()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("goroutines fetchAll started still running after it returned")
		}
	}

	var wg sync.WaitGroup
	if !newStore().fetchAll(t.Context(), &wg, tasks) {
		t.Fatal("fetchAll returned false with its context live")
	}
	for _, task := range tasks {
		if !store.SegmentOnDisk(loc.Dir(), task.SegNo) {
			t.Errorf("segment %d not on disk when fetchAll returned", task.SegNo)
		}
	}
	joined(&wg)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var cancelled sync.WaitGroup
	if newStore().fetchAll(ctx, &cancelled, tasks) {
		t.Error("fetchAll returned true with its context ended")
	}
	joined(&cancelled)
}
