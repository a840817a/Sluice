package export

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

const fixtures = "../../testdata/cenc"

// fixRep is one Representation of the fixtures, stored under the short ID the
// tests give it.
type fixRep struct {
	id, mediaType, asID, dir string
}

var (
	videoRep = fixRep{"v", "video", "0", "video/avc1"}
	audioRep = fixRep{"a", "audio", "1", "audio/und/mp4a.40.2"}
)

func loc(dataDir, channel, period string, r fixRep) store.RepLocation {
	return store.RepLocation{DataDir: dataDir, ChannelID: channel, PeriodID: period,
		MediaType: r.mediaType, ASID: r.asID, RepID: r.id}
}

// seed stores variant's Representations as one Period of channel and returns
// each one's location.
func seed(t *testing.T, dataDir, channel, period, variant string, reps ...fixRep) {
	t.Helper()
	for _, r := range reps {
		l := loc(dataDir, channel, period, r)
		if err := os.MkdirAll(l.Dir(), 0o755); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(fixtures, variant, r.dir)
		copyFile(t, filepath.Join(src, "init.mp4"), l.InitPath())
		segs, _ := filepath.Glob(filepath.Join(src, "seg-*.m4s"))
		for _, s := range segs {
			var n uint64
			if _, err := fmt.Sscanf(filepath.Base(s), "seg-%d.m4s", &n); err != nil {
				t.Fatal(err)
			}
			copyFile(t, s, l.SegmentPath(n, store.ExtFMP4))
		}
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func patchFile(t *testing.T, path string, old, new string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(old)) {
		t.Fatalf("%s has no %q to patch", path, old)
	}
	if len(old) != len(new) {
		t.Fatalf("patch %q -> %q changes the length", old, new)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(b, []byte(old), []byte(new)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// vodView builds the VOD index of channel from what is stored and describes
// the channel to Inspect.
func vodView(t *testing.T, dataDir, channel string) View {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishAVBarrier)
	if err := index.RebuildFromDiskForVOD(ci, dataDir, channel); err != nil {
		t.Fatal(err)
	}
	return View{Running: true, VOD: true, Index: ci}
}

func sel(video string, audio ...string) Selection {
	if audio == nil {
		audio = []string{}
	}
	return Selection{VideoRep: video, AudioReps: audio}
}

func codes(rs []Reason) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, r.Code)
	}
	return out
}

func hasCode(rs []Reason, code string) bool {
	for _, r := range rs {
		if r.Code == code {
			return true
		}
	}
	return false
}

// muxedInit returns video's init with audio's trak added: two tracks in one
// init, as a muxed HLS fMP4 variant has.
func muxedInit(t *testing.T, video, audio []byte) []byte {
	t.Helper()
	find := func(b []byte, typ string) (start, end int) {
		for off := 0; off+8 <= len(b); {
			size := int(binary.BigEndian.Uint32(b[off:]))
			if string(b[off+4:off+8]) == typ {
				return off, off + size
			}
			off += size
		}
		t.Fatalf("no %s box", typ)
		return
	}
	ms, me := find(video, "moov")
	as, ae := find(audio, "moov")
	// The first trak of audio's moov body.
	body := audio[as+8 : ae]
	ts, te := find(body, "trak")
	trak := body[ts:te]
	moov := append(append([]byte{}, video[ms+8:me]...), trak...)
	out := append([]byte{}, video[:ms]...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(moov)+8))
	out = append(out, "moov"...)
	out = append(out, moov...)
	return append(out, video[me:]...)
}

// directRunner makes a Runner whose executor inspects and writes without the
// channel's locks: what the channel adapter does minus the locking.
func directRunner(t *testing.T, dataDir string, view func() View) *Runner {
	t.Helper()
	r := NewRunner(dataDir, func(ctx context.Context, w *Work) error {
		p := Inspect(view(), w.Job.Selection)
		if !p.Eligible {
			return &FailError{Failure{Code: p.Reasons[0].Code, Detail: p.Reasons[0].Detail, Reasons: p.Reasons}}
		}
		return w.Write(ctx, p)
	})
	t.Cleanup(r.Close)
	return r
}

func waitDone(t *testing.T, r *Runner, id string) Job {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := r.Get(id); ok && !j.Active() {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	j, _ := r.Get(id)
	t.Fatalf("export %s did not end: %+v", id, j)
	return Job{}
}

func waitState(t *testing.T, r *Runner, id, state string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if j, ok := r.Get(id); ok && j.State == state {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	j, _ := r.Get(id)
	t.Fatalf("export %s never reached %s: %+v", id, state, j)
}
