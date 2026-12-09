package channel

import (
	"context"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/mp4box"
)

// A live DASH origin whose SegmentTemplates omit @timescale (default 1) is
// ingested with segment durations: the A/V barrier publishes its video and
// audio, and a limited channel trims it to its history_max_age.
func TestHistoryTrimsATemplateWithoutTimescale(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ast := time.Now().Add(-60 * time.Second)
	seg := regexp.MustCompile(`^/([va])(\d+)\.m4s$`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/live.mpd":
			w.Header().Set("Content-Type", "application/dash+xml")
			fmt.Fprintf(w, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="%s" minimumUpdatePeriod="PT2S" timeShiftBufferDepth="PT300S"><Period id="p0" start="PT0S" duration="PT40S"><AdaptationSet mimeType="video/mp4" contentType="video"><SegmentTemplate duration="2" media="v$Number$.m4s" initialization="vi.mp4" startNumber="0"/><Representation id="v0" bandwidth="1000000" codecs="avc1.4d401f"/></AdaptationSet><AdaptationSet mimeType="audio/mp4" contentType="audio"><SegmentTemplate duration="2" media="a$Number$.m4s" initialization="ai.mp4" startNumber="0"/><Representation id="a0" bandwidth="128000" codecs="mp4a.40.2"/></AdaptationSet></Period></MPD>`,
				ast.UTC().Format(time.RFC3339))
		case r.URL.Path == "/vi.mp4":
			_, _ = w.Write(timescaleInit(90000))
		case r.URL.Path == "/ai.mp4":
			_, _ = w.Write(timescaleInit(48000))
		default:
			m := seg.FindStringSubmatch(r.URL.Path)
			if m == nil {
				http.NotFound(w, r)
				return
			}
			n, _ := strconv.ParseUint(m[2], 10, 64)
			scale := uint64(90000)
			if m[1] == "a" {
				scale = 48000
			}
			_, _ = w.Write(timescaleSegment(n * 2 * scale))
		}
	}))
	t.Cleanup(srv.Close)

	gw := configForTest(t)
	gw.Window.Depth = 6 * time.Second
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	cfg := limitedDASH("20s", "")
	cfg.SourceURL = srv.URL + "/live.mpd"
	rt, err := m.startForTest(context.Background(), "ch", cfg)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	// The period ended 20 s ago: the live window lists 1..19 of it and no
	// more.
	for len(heldNumbers(rt, "p0", "0", "v0")) < 19 || len(heldNumbers(rt, "p0", "1", "a0")) < 19 {
		if time.Now().After(deadline) {
			t.Fatalf("v0 holds %v, a0 %v after 20 s, want 1..19 each",
				heldNumbers(rt, "p0", "0", "v0"), heldNumbers(rt, "p0", "1", "a0"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, r := range []struct{ as, id string }{{"0", "v0"}, {"1", "a0"}} {
		if n := len(rt.liveIndex.FindRep("p0", r.as, r.id).Published()); n < 15 {
			t.Errorf("%s has %d segments published, want the barrier to publish what both hold", r.id, n)
		}
	}
	// Every file is old by now, so only the media time decides.
	rt.trimmer.now = func() time.Time { return time.Now().Add(time.Hour) }
	mustPass(t, rt)
	for _, r := range []struct{ as, id string }{{"0", "v0"}, {"1", "a0"}} {
		if got := heldNumbers(rt, "p0", r.as, r.id); !slices.Equal(got, span(10, 19)) {
			t.Errorf("%s holds %v after the pass, want the newest 20 s: 10..19", r.id, short(got))
		}
	}
	if got := warnedReps(logs.String(), "has no segment durations"); len(got) > 0 {
		t.Errorf("untimed warnings name %v, want none", got)
	}
}

// timescaleInit is an init whose mdhd carries timescale.
func timescaleInit(timescale uint32) []byte {
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], timescale)
	return mp4box.Make("moov", mp4box.Make("trak", mp4box.Make("mdia", mp4box.Make("mdhd", mdhd))))
}

// timescaleSegment is a media segment whose tfdt carries bmdt.
func timescaleSegment(bmdt uint64) []byte {
	b := make([]byte, 12)
	b[0] = 1
	binary.BigEndian.PutUint64(b[4:], bmdt)
	moof := mp4box.Make("moof", mp4box.Make("traf", mp4box.Make("tfdt", b)))
	return append(moof, mp4box.Make("mdat", []byte{0, 0, 0, 0})...)
}
