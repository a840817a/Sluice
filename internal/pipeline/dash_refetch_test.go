package pipeline

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/cenc/cenctest"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/fetch"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/progress"
	"github.com/a840817a/sluice/internal/queue"
)

const (
	cencVideoKey = "10101010101010101010101010101010:00112233445566778899aabbccddeeff"
	// rotationKey's KID appears only in a fragment's own seig sample group.
	rotationKey = "50505050505050505050505050505050:505152535455565758595a5b5c5d5e5f"
)

func parseKey(t *testing.T, s string) cenc.Key {
	t.Helper()
	k, err := cenc.ParseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// rotatedVideoSegment is the clear fixture's first video segment encrypted
// with every sample in the fragment's own seig group under rotation's KID,
// and the samples outside it under def's.
func rotatedVideoSegment(t *testing.T, def, rotation cenc.Key) []byte {
	t.Helper()
	clear, err := os.ReadFile("../../testdata/cenc/clear/video/avc1/seg-1.m4s")
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(clear, []byte("trun"))
	if i < 0 {
		t.Fatal("segment has no trun")
	}
	groups := make([]uint32, binary.BigEndian.Uint32(clear[i+8:]))
	for n := range groups {
		groups[n] = cenctest.LocalBase + 1
	}
	seg, err := cenctest.Rotate(clear, cenctest.Rotation{
		Default: cenctest.Group{Protected: true, IVSize: 16, KID: def.KID},
		Local:   []cenctest.Group{{Protected: true, IVSize: 8, KID: rotation.KID}},
		Index:   groups,
		Keys:    map[[16]byte][16]byte{def.KID: def.Value, rotation.KID: rotation.Value},
	})
	if err != nil {
		t.Fatal(err)
	}
	return seg
}

// plannedRefetch returns what r's refetch plans against starts, as Run
// hands it to a FetchBack that stores nothing, so every record stays. With
// the VOD served, Run plans once at start and once more for the wake-up
// AddKeys sends, and the second plan ends it before any hand-over. That
// AddKeys adds no key.
func plannedRefetch(t *testing.T, r *dashdecrypt.Registry, starts map[string]float64) []*queue.SegmentTask {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan struct{})
	close(served)
	plans := 0
	var got []*queue.SegmentTask
	r.AddKeys(nil, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, dashdecrypt.Hooks{
			Exclusive: func(_ context.Context, fn func() error) error { return fn() },
			Settled:   func(dashdecrypt.ASKey, error) {},
			VODServed: served,
			VODStarts: func() map[string]float64 {
				if plans++; plans == 2 {
					cancel()
				}
				return starts
			},
			FetchBack: func(_ context.Context, tasks []*queue.SegmentTask) []*queue.SegmentTask {
				got = tasks
				return nil
			},
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the refetch did not plan twice")
	}
	return got
}

// A refetch into a VOD stores a withheld segment without ending its record,
// which the VOD ends once it has republished naming it; a live ingest that
// stores a withheld segment after all ends the record there and then.
func TestDASHDecryptRefetchLeavesTheRecord(t *testing.T) {
	video, rotation := parseKey(t, cencVideoKey), parseKey(t, rotationKey)
	init, err := os.ReadFile("../../testdata/cenc/cenc/video/avc1/init.mp4")
	if err != nil {
		t.Fatal(err)
	}
	seg := rotatedVideoSegment(t, video, rotation)

	for _, tc := range []struct {
		name       string
		protection func(*dashdecrypt.Registry) Protection
		recorded   bool
	}{
		{"DASHDecryptRefetch", DASHDecryptRefetch, true},
		{"DASHDecrypt", DASHDecrypt, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reg, err := dashdecrypt.Open(dir, "ch", cenc.KeySet{video.KID: video.Value}, 0)
			if err != nil {
				t.Fatal(err)
			}
			in := intakeOf(config.Config{Store: config.StoreConfig{DataDir: dir}}, "ch",
				index.NewChannelIndex(index.PublishImmediately, index.Retention{}))
			in.inits.protection = tc.protection(reg)
			task := &queue.SegmentTask{ChannelID: "ch", PeriodID: "p0", ASID: "0", RepID: "v0",
				MediaType: index.MediaVideo, SegNo: 1, Format: queue.FormatFMP4}
			if _, err := in.inits.finishInit(t.Context(), task, location(dir, task).InitPath(), init); err != nil {
				t.Fatal(err)
			}

			// Withheld: its samples rotate to a KID with no key.
			if out := in.Store(t.Context(), task, slices.Clone(seg)); out.Stored || out.Stage != StageDecrypt {
				t.Fatalf("Outcome = %+v, want refused at decrypt", out)
			}
			reg.AddKeys([]cenc.Key{rotation}, nil)
			if got := plannedRefetch(t, reg, nil); len(got) != 1 || got[0].RepKey() != task.RepKey() || got[0].SegNo != task.SegNo {
				t.Fatalf("planned refetch = %+v, want the withheld segment", got)
			}

			if out := in.Store(t.Context(), task, slices.Clone(seg)); !out.Stored {
				t.Fatalf("Outcome = %+v with the key held, want stored", out)
			}
			if got := len(plannedRefetch(t, reg, nil)) == 1; got != tc.recorded {
				t.Errorf("segment still recorded after it was stored: %v, want %v", got, tc.recorded)
			}
		})
	}
}

// A processor stopped after it withheld a segment leaves the record on
// disk: its protection's wait writes it, with no flusher running and no
// Flush called by anyone else, so a restart still knows what to fetch.
func TestDASHDecryptStopLeavesWithheldOnDisk(t *testing.T) {
	video, rotation := parseKey(t, cencVideoKey), parseKey(t, rotationKey)
	init, err := os.ReadFile("../../testdata/cenc/cenc/video/avc1/init.mp4")
	if err != nil {
		t.Fatal(err)
	}
	seg := rotatedVideoSegment(t, video, rotation)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/init" {
			_, _ = w.Write(init)
			return
		}
		_, _ = w.Write(seg)
	}))
	t.Cleanup(origin.Close)

	dir := t.TempDir()
	reg, err := dashdecrypt.Open(dir, "ch", cenc.KeySet{video.KID: video.Value}, 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Store: config.StoreConfig{DataDir: dir, KeepAllSegments: true}, Worker: config.WorkerConfig{FetchWorkers: 1, MaxRetriesStatic: 1}}
	broker := queue.NewBroker(100)
	pool := fetch.NewPool(fetch.NewFetcher(nil, nil, 1<<20, time.Second), broker, cfg.Worker.FetchWorkers)
	p := NewProcessor(cfg, "ch", index.NewChannelIndex(index.PublishImmediately, index.Retention{}), broker)
	p.SetProtection(DASHDecrypt(reg))
	prog := progress.New()
	p.SetProgress(prog)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pool.Run(ctx) }()
	go func() { defer wg.Done(); p.Run(ctx, pool) }()

	task := &queue.SegmentTask{ChannelID: "ch", PeriodID: "p0", ASID: "0", RepID: "v0",
		MediaType: index.MediaVideo, SegNo: 1, Format: queue.FormatFMP4,
		URL: origin.URL + "/media/1", InitURL: origin.URL + "/init"}
	if !broker.PushPreserving(t.Context(), task) {
		t.Fatal("admission failed")
	}
	// Withheld: its samples rotate to a KID with no key.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if e := prog.Snapshot().LastSegmentError; e != nil && e.Stage == StageDecrypt {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the segment was not refused at decrypt: %+v", prog.Snapshot().LastSegmentError)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	wg.Wait()
	raw, err := os.ReadFile(filepath.Join(location(dir, task).ASDir(), dashdecrypt.StateFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"withheld"`)) || !bytes.Contains(raw, []byte(`"number":1`)) {
		t.Errorf("%s after the processor stopped holds no withheld segment 1:\n%s", dashdecrypt.StateFileName, raw)
	}
}
