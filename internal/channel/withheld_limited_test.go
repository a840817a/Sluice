package channel

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/cenc/cenctest"
	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/pipeline"
	"github.com/a840817a/sluice/internal/store"
)

// The registry opens unbounded for every mode that keeps its VOD whole, and
// bounded only for a window that deletes what it ages out: limited history
// takes no bound, so its refetch applies no adjoin filter and no cap.
func TestWithheldBoundByHistory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		history gocfg.HistoryMode
		cleanup gocfg.CleanupMode
		trims   bool
		want    int
	}{
		{"unset", "", gocfg.CleanupOnExpire, false, 0},
		{"all", gocfg.HistoryAll, gocfg.CleanupOnExpire, false, 0},
		{"window, on_expire", gocfg.HistoryWindow, gocfg.CleanupOnExpire, false, withheldSafetyCap},
		{"window, cleanup disabled", gocfg.HistoryWindow, gocfg.CleanupDisabled, false, 0},
		{"limited", gocfg.HistoryLimited, gocfg.CleanupOnExpire, true, 0},
		{"limited, cleanup disabled", gocfg.HistoryLimited, gocfg.CleanupDisabled, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gw gocfg.Config
			gw.Store.History, gw.Store.Cleanup = tc.history, tc.cleanup
			ret := pipeline.Retention(channelGatewayConfig(gw, Config{}))
			if ret.Trims != tc.trims {
				t.Errorf("Retention %+v: Trims = %v, want %v", ret, ret.Trims, tc.trims)
			}
			if got := withheldBound(ret); got != tc.want {
				t.Errorf("withheldBound(%+v) = %d, want %d", ret, got, tc.want)
			}
		})
	}
}

// newLimitedWithheldChannel is newWithheldChannel for a channel whose
// history is limited: its registry and index as the runtime opens them.
func newLimitedWithheldChannel(t *testing.T) *withheldChannel {
	t.Helper()
	dir := t.TempDir()
	var gwCfg gocfg.Config
	gwCfg.Store.DataDir = dir
	gwCfg.Store.Cleanup = gocfg.CleanupOnExpire
	cfg := Config{SourceURL: "http://origin/live.mpd", KeyMode: KeyModeDecrypt,
		ContentKeys: []string{withheldVideoKey}, History: "limited", HistoryMaxAge: "168h"}
	r, err := openDecryptRegistry(gwCfg, "c", cfg)
	if err != nil {
		t.Fatal(err)
	}
	ret := pipeline.Retention(channelGatewayConfig(gwCfg, cfg))
	if !ret.Trims || ret.Bounded {
		t.Fatalf("retention %+v, want an unbounded index that trims", ret)
	}
	c := &withheldChannel{dir: dir, r: r, ci: index.NewChannelIndex(index.PublishImmediately, ret)}

	init, err := os.ReadFile(filepath.Join(cencFixtures, "cenc", "video", "avc1", "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(b []byte) error {
		return store.Write(store.RepLocation{DataDir: dir, ChannelID: "c", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "v0"}.InitPath(), b)
	}
	if err := r.StoreInit(context.Background(), c.videoTask(0, 0), init, false, nil, write); err != nil {
		t.Fatal(err)
	}
	clear, err := os.ReadFile(filepath.Join(cencFixtures, "clear", "video", "avc1", "seg-1.m4s"))
	if err != nil {
		t.Fatal(err)
	}
	def, rot := parseTestKey(t, withheldVideoKey), parseTestKey(t, withheldRotationKey)
	i := bytes.Index(clear, []byte("trun"))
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

// Withheld segments the live index of a limited channel never trimmed come
// back into the VOD, including a block older than everything the VOD
// stored, which a window channel that deleted what it aged out drops: the
// limit keeps that history. Once a trim moves the period's start past the
// block, it goes with its media (S3).
func TestLimitedChannelKeepsAWithheldBlockThatDoesNotAdjoinTheVOD(t *testing.T) {
	const d = withheldVideoTS
	c := newLimitedWithheldChannel(t)
	// 10..14 are stored; 1..3 are an older, withheld block with 4..9
	// missing between, which does not adjoin the VOD's first segment.
	for n := uint64(10); n <= 14; n++ {
		c.storeVideo(n, d)
	}
	for n := uint64(1); n <= 3; n++ {
		c.withholdVideo(t, n, d)
	}
	want := slices.Concat(seq(1, 3), seq(10, 14))
	if got := c.vodVideo(t); !slices.Equal(got, want) {
		t.Errorf("VOD video %v, want %v: the old block must come back", got, want)
	}

	// The same shape under a window that deletes what it ages out drops it.
	w := newWithheldChannel(t, index.Window{Depth: 120 * time.Second, SafeEdge: 6 * time.Second})
	for n := uint64(10); n <= 14; n++ {
		w.storeVideo(n, d)
	}
	for n := uint64(1); n <= 3; n++ {
		w.withholdVideo(t, n, d)
	}
	if got := w.vodVideo(t); !slices.Equal(got, seq(10, 14)) {
		t.Errorf("window VOD video %v, want 10..14", got)
	}

	// A trim that moves the period's start to 10 s in drops what plays
	// before it, the block included, right away.
	c.ci.TrimRep(index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}, 10)
	if since, ok := c.ci.RetainedSince("p0"); !ok || since != 10 {
		t.Fatalf("RetainedSince = %v, %v; want 10", since, ok)
	}
	c.r.Trimmed(c.ci.RetainedSince)
	if got := c.vodVideo(t); !slices.Equal(got, seq(11, 14)) {
		t.Errorf("VOD video after the trim %v, want 11..14", got)
	}
}
