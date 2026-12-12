package channel

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/cenc/cenctest"
	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/dashdecrypt"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

const (
	cencFixtures = "../../testdata/cenc"
	// withheldVideoKey is the cenc video fixture's key; withheldRotationKey
	// is one a rotated segment's samples need and no init names.
	withheldVideoKey    = "10101010101010101010101010101010:00112233445566778899aabbccddeeff"
	withheldRotationKey = "50505050505050505050505050505050:505152535455565758595a5b5c5d5e5f"
	// withheldVideoTS is the cenc video fixture's track timescale.
	withheldVideoTS = 12288
)

// withheldChannel is a DASH decrypt channel that deletes what its index
// ages out (history window, cleanup on_expire), with its registry
// opened and its live index built as the runtime builds them.
type withheldChannel struct {
	dir string
	r   *dashdecrypt.Registry
	ci  *index.ChannelIndex
	// seg is a video segment whose samples rotate to withheldRotationKey.
	seg []byte
}

func newWithheldChannel(t *testing.T, window index.Window) *withheldChannel {
	t.Helper()
	dir := t.TempDir()
	var gwCfg gocfg.Config
	gwCfg.Store.DataDir = dir
	gwCfg.Store.Cleanup = gocfg.CleanupOnExpire
	gwCfg.Window.Depth, gwCfg.Window.SafeEdgeBuffer = window.Depth, window.SafeEdge
	cfg := Config{SourceURL: "http://origin/live.mpd", KeyMode: KeyModeDecrypt,
		ContentKeys: []string{withheldVideoKey}, History: "window"}
	r, err := openDecryptRegistry(gwCfg, "c", cfg)
	if err != nil {
		t.Fatal(err)
	}
	ret := pipeline.Retention(channelGatewayConfig(gwCfg, cfg))
	if !ret.Bounded || !ret.DeleteExpired {
		t.Fatalf("retention %+v, want a bounded index that deletes what it ages out", ret)
	}
	c := &withheldChannel{dir: dir, r: r, ci: index.NewChannelIndex(index.PublishImmediately, ret)}

	init, err := os.ReadFile(filepath.Join(cencFixtures, "cenc", "video", "avc1", "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	vt := c.videoTask(0, 0)
	write := func(b []byte) error {
		return store.Write(store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}.InitPath(), b)
	}
	if err := r.StoreInit(context.Background(), vt, init, false, nil, write); err != nil {
		t.Fatal(err)
	}

	clear, err := os.ReadFile(filepath.Join(cencFixtures, "clear", "video", "avc1", "seg-1.m4s"))
	if err != nil {
		t.Fatal(err)
	}
	def, rot := parseTestKey(t, withheldVideoKey), parseTestKey(t, withheldRotationKey)
	i := bytes.Index(clear, []byte("trun"))
	if i < 0 {
		t.Fatal("segment has no trun")
	}
	groups := make([]uint32, binary.BigEndian.Uint32(clear[i+8:]))
	for n := range groups {
		groups[n] = cenctest.LocalBase + 1
	}
	c.seg, err = cenctest.Rotate(clear, cenctest.Rotation{
		Default: cenctest.Group{Protected: true, IVSize: 16, KID: def.KID},
		Local:   []cenctest.Group{{Protected: true, IVSize: 8, KID: rot.KID}},
		Index:   groups,
		Keys:    map[[16]byte][16]byte{def.KID: def.Value, rot.KID: rot.Value},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func parseTestKey(t *testing.T, s string) cenc.Key {
	t.Helper()
	k, err := cenc.ParseKey(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// videoTask is video segment n of v0, d ticks of withheldVideoTS long.
func (c *withheldChannel) videoTask(n, d uint64) *queue.SegmentTask {
	return &queue.SegmentTask{ChannelID: "c", PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: "video",
		SegNo: n, Duration: d, Timescale: withheldVideoTS,
		ASInits: []queue.InitRef{{RepID: "v0", InitURL: "http://origin/v0"}}}
}

// storeVideo stores segment n as intake does: commit, then report it.
func (c *withheldChannel) storeVideo(n, d uint64) {
	c.ci.Commit(index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo},
		index.SegmentState{SegNo: n, StartPTS: int64((n - 1) * d), EndPTS: int64(n * d), Timescale: withheldVideoTS, Path: "v"})
	c.r.SegmentStored(c.videoTask(n, d), c.ci.RetainedSince)
}

// withholdVideo offers segment n, playing from (n-1)·d, without its key.
func (c *withheldChannel) withholdVideo(t *testing.T, n, d uint64) {
	t.Helper()
	seg := slices.Clone(c.seg)
	i := bytes.Index(seg, []byte("tfdt"))
	if i < 0 {
		t.Fatal("segment has no tfdt")
	}
	if seg[i+4] == 1 {
		binary.BigEndian.PutUint64(seg[i+8:], (n-1)*d)
	} else {
		binary.BigEndian.PutUint32(seg[i+8:], uint32((n-1)*d))
	}
	if err := c.r.DecryptSegment(c.videoTask(n, d), seg); err == nil {
		t.Fatal("decrypted without the rotation key")
	}
}

// storeAudio stores audio segment n, sec seconds long, as intake does.
func (c *withheldChannel) storeAudio(n uint64, sec int) {
	start := int64(n-1) * int64(sec) * 1000
	c.ci.Commit(index.RepRef{PeriodID: "p0", ASID: "1", RepID: "a0", MediaType: index.MediaAudio},
		index.SegmentState{SegNo: n, StartPTS: start, EndPTS: start + int64(sec)*1000, Timescale: 1000, Path: "a"})
	c.r.SegmentStored(&queue.SegmentTask{ChannelID: "c", PeriodID: "p0", ASID: "1", RepID: "a0", MediaType: "audio", SegNo: n}, c.ci.RetainedSince)
}

// vodVideo adds the rotation key and returns v0's segment numbers in the
// VOD: what the live index still holds, which is what is left on disk, and
// what the refetch is planned to fetch back against the VOD's starts.
func (c *withheldChannel) vodVideo(t *testing.T) []uint64 {
	t.Helper()
	c.r.AddKeys([]cenc.Key{parseTestKey(t, withheldRotationKey)}, nil)
	snap := c.ci.Snapshot()
	var vod []uint64
	for _, s := range snap.Published("p0", "0", "v0") {
		vod = append(vod, s.SegNo)
	}
	for _, tk := range plannedRefetch(t, c.r, vodStarts(snap)) {
		vod = append(vod, tk.SegNo)
	}
	slices.Sort(vod)
	return slices.Compact(vod)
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

// A run of withheld segments longer than the live ring comes back whole
// into the VOD of a channel that deletes what it ages out. Withheld
// segments commit nothing, so nothing pushes the representation's earlier
// stored segments out of its ring, and while no AdaptationSet stores, the
// window does not move either: the VOD holds those stored segments, and
// the record must hold every withheld one after them, or the VOD has a hole
// between the two.
func TestWithheldRunLongerThanTheRingLeavesNoHoleInTheVOD(t *testing.T) {
	defaultWindow := index.Window{Depth: 120 * time.Second, SafeEdge: 6 * time.Second}
	cases := []struct {
		name string
		// segSec is the video segment duration; segments 1..stored are
		// stored, stored+1..last withheld.
		segSec       uint64
		stored, last uint64
		// audioSec, when set, stores audio throughout, so the period's edge
		// moves and the index expires by time.
		audioSec int
	}{
		// Every AdaptationSet lacks the key: nothing commits.
		{name: "edge stalled", segSec: 2, stored: 30, last: 180},
		// Only video lacks it, and the default 126 s window spans more than
		// 120 one-second segments.
		{name: "audio stored", segSec: 1, stored: 10, last: 135, audioSec: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newWithheldChannel(t, defaultWindow)
			d := tc.segSec * withheldVideoTS
			audio := uint64(1)
			for n := uint64(1); n <= tc.last; n++ {
				for tc.audioSec > 0 && (audio-1)*uint64(tc.audioSec) < n*tc.segSec {
					c.storeAudio(audio, tc.audioSec)
					audio++
				}
				if n <= tc.stored {
					c.storeVideo(n, d)
				} else {
					c.withholdVideo(t, n, d)
				}
			}
			vod := c.vodVideo(t)
			if len(vod) == 0 {
				t.Fatal("the VOD holds no video")
			}
			var holes []uint64
			for i := 1; i < len(vod); i++ {
				for n := vod[i-1] + 1; n < vod[i]; n++ {
					holes = append(holes, n)
				}
			}
			if len(holes) > 0 {
				t.Errorf("VOD video %d..%d lacks segments %d..%d (%d): withheld records dropped",
					vod[0], vod[len(vod)-1], holes[0], holes[len(holes)-1], len(holes))
			}
			if vod[len(vod)-1] != tc.last {
				t.Errorf("VOD video ends at %d, want %d", vod[len(vod)-1], tc.last)
			}
		})
	}
}

// The record still has a ceiling, so a stall that never ends cannot grow
// decrypt.json without bound: past withheldSafetyCap the oldest withheld
// records are dropped. The first drop of an episode over the cap warns once,
// naming it; the later ones are not logged.
func TestWithheldRecordStopsAtTheSafetyCap(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c := newWithheldChannel(t, index.Window{Depth: 120 * time.Second, SafeEdge: 6 * time.Second})
	// Segment 1 is stored, so the VOD holds the period; 2..cap+6 are
	// withheld, five more than the cap.
	const d = withheldVideoTS
	last := uint64(withheldSafetyCap + 6)
	c.storeVideo(1, d)
	for n := uint64(2); n <= last; n++ {
		c.withholdVideo(t, n, d)
	}
	vod := c.vodVideo(t)
	want := append([]uint64{1}, seq(7, last)...)
	if !slices.Equal(vod, want) {
		t.Errorf("VOD video: %d segments %v..%v, want 1 and the newest %d withheld, 7..%d",
			len(vod), vod[:min(2, len(vod))], vod[max(0, len(vod)-1):], withheldSafetyCap, last)
	}
	var warns []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "withheld") {
			warns = append(warns, line)
		}
	}
	if len(warns) != 1 {
		t.Fatalf("%d withheld warnings for 5 drops, want one for the episode:\n%s", len(warns), strings.Join(warns, "\n"))
	}
	for _, want := range []string{"channel=c", "period=p0", "as=0", "rep=v0", "dropped=1", "first=2", "last=2", "cap=1200"} {
		if !strings.Contains(warns[0], want) {
			t.Errorf("first warning lacks %q:\n%s", want, warns[0])
		}
	}
	// The key arrives for the newest, which the origin offers again and the
	// channel stores: the record is under its cap, and the episode ends.
	c.storeVideo(last, d)
	var ends int
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "back under its safety cap") && strings.Contains(line, "dropped=5 first=2 last=6") {
			ends++
		}
	}
	if ends != 1 {
		t.Errorf("%d lines ending the episode with 5 dropped, 2..6, want 1:\n%s", ends, logs.String())
	}
}

// seq returns from..to.
func seq(from, to uint64) []uint64 {
	var out []uint64
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}
