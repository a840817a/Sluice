package manifest

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/hlsdesc"
	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

var updateGoldens = flag.Bool("update", false, "rewrite testdata/nohole from the code")

// A manifest of segments without a hole is what it was before the generator
// cut holes: testdata/nohole holds the output of the generator that did not
// cut, one file per case, and Generate must still write those bytes. Refresh
// them with -update only for a change that is meant to alter such manifests.

const goldenTemplate = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="TYPE" minBufferTime="PT2S"
     mediaPresentationDuration="PT20S" availabilityStartTime="2026-01-01T00:00:00Z" minimumUpdatePeriod="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-live:2011">
PERIODS
</MPD>`

// goldenPeriod is a period with a video set (v0 published, v1 not yet), an
// audio set and a text set.
func goldenPeriod(id, attrs string) string {
	return `  <Period id="` + id + `"` + attrs + `>
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <SegmentTemplate timescale="90000" duration="180000" startNumber="1" initialization="v0/init.mp4" media="v0/$Number$.m4s"/>
      </Representation>
      <Representation id="v1" bandwidth="400000" codecs="avc1.64001f" width="320" height="180">
        <SegmentTemplate timescale="90000" duration="180000" startNumber="1" presentationTimeOffset="9000" initialization="v1/init.mp4" media="v1/$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet id="2" mimeType="audio/mp4" contentType="audio">
      <Representation id="a0" bandwidth="128000" codecs="mp4a.40.2">
        <SegmentTemplate timescale="48000" duration="96000" startNumber="1" initialization="a0/init.mp4" media="a0/$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet id="3" mimeType="application/mp4" contentType="text" lang="en">
      <Representation id="t0" bandwidth="1000" codecs="wvtt">
        <SegmentTemplate timescale="1000" duration="2000" startNumber="1" initialization="t0/init.mp4" media="t0/$Number$.m4s"/>
      </Representation>
    </AdaptationSet>
  </Period>`
}

func goldenOrigin(typ string, periods ...string) string {
	return strings.NewReplacer("TYPE", typ, "PERIODS", strings.Join(periods, "\n")).Replace(goldenTemplate)
}

// goldenTracks is v0, a0 and t0 of period id, each holding spans.
func goldenTracks(id string, spans []span) []track {
	return []track{video(id, "v0", spans), audio(id, "a0", spans), text(id, "t0", spans)}
}

func goldenConfig(mode Mode) GeneratorConfig {
	return GeneratorConfig{
		Mode:              mode,
		GatewayBaseURL:    "https://gw.example.com",
		ChannelID:         "ch1",
		Window:            index.Window{Depth: 10 * time.Second, SafeEdge: 2 * time.Second},
		StaticIngestStart: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Now:               time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC),
	}
}

func TestManifestsWithoutAHoleAreUnchanged(t *testing.T) {
	single := goldenOrigin("dynamic", goldenPeriod("p0", ` start="PT0S" duration="PT20S"`))
	multi := goldenOrigin("dynamic",
		goldenPeriod("p0", ` start="PT0S" duration="PT10S"`),
		goldenPeriod("p0.r1", ` start="PT10S" duration="PT10S"`))
	singleSpans := nos(1, 10)
	gapSpans := []span{{1, 4, 0}, {5, 10, 180000 * 3}} // consecutive numbers, a gap in time
	multiTracks := append(goldenTracks("p0", nos(1, 5)), goldenTracks("p0.r1", nos(1, 5))...)
	// The second period starts a segment late and ends a segment early.
	trimmedTracks := append(goldenTracks("p0", nos(1, 5)), goldenTracks("p0.r1", nos(2, 4))...)
	// A period whose segments all lie before its neighbour's.
	missingStart := append(goldenTracks("p0", nos(1, 5)), goldenTracks("p0.r1", nos(3, 6))...)

	const segmentList = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT20S" minBufferTime="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">
  <Period id="p0">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <SegmentList timescale="90000" duration="180000" startNumber="1">
          <Initialization sourceURL="init.mp4"/>
          <SegmentURL media="seg-1.m4s"/><SegmentURL media="seg-2.m4s"/><SegmentURL media="seg-3.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	const segmentBase = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT20S" minBufferTime="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">
  <Period id="p0">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <BaseURL>video.mp4</BaseURL>
        <SegmentBase timescale="90000" indexRange="200-300"><Initialization range="0-199"/></SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	// v9 is in the index but not in the origin description, and longer than
	// the rest, so a duration that counts it shows.
	unnamed := append(goldenTracks("p0", singleSpans), video("p0", "v9", nos(1, 12)))
	// Timestamps that rewind inside a period (an HLS discontinuity keeps the
	// period), with every number present.
	rewound := func(id string) []track {
		return at(1000,
			video(id, "v0", []span{{1, 3, 0}, {4, 6, -100 * 90000}}),
			audio(id, "a0", []span{{1, 3, 0}, {4, 6, -100 * 48000}}),
			text(id, "t0", []span{{1, 3, 0}, {4, 6, -100 * 1000}}))
	}
	videoOnly := func(spans []span) []track { return []track{video("p0", "v0", spans)} }

	cases := []struct {
		name   string
		origin string
		mode   Mode
		tracks []track
	}{
		{"live", single, ModeLive, goldenTracks("p0", singleSpans)},
		{"live-time-gap", single, ModeLive, goldenTracks("p0", gapSpans)}, // window deep enough to hold the gap
		{"live-first-missing", single, ModeLive, goldenTracks("p0", nos(3, 10))},
		{"live-multi-period", multi, ModeLive, multiTracks},
		{"live-period-missing-start", multi, ModeLive, missingStart},
		{"live-unnamed-representation", single, ModeLive, unnamed},
		{"vod-unnamed-representation", single, ModeVOD, unnamed},
		{"live-rewind", single, ModeLive, rewound("p0")},
		{"static-ingesting-rewind", single, ModeStaticIngesting, rewound("p0")},
		{"static-rewind", single, ModeStatic, rewound("p0")},
		{"vod-rewind", single, ModeVOD, rewound("p0")},
		{"vod-rewind-multi-period", multi, ModeVOD, append(rewound("p0"), goldenTracks("p0.r1", nos(1, 4))...)},
		{"static-ingesting", single, ModeStaticIngesting, goldenTracks("p0", singleSpans)},
		{"static-ingesting-multi-period", multi, ModeStaticIngesting, multiTracks},
		{"static", single, ModeStatic, goldenTracks("p0", singleSpans)},
		{"static-time-gap", single, ModeStatic, goldenTracks("p0", gapSpans)},
		{"static-multi-period", multi, ModeStatic, multiTracks},
		{"vod", single, ModeVOD, goldenTracks("p0", singleSpans)},
		{"vod-time-gap", single, ModeVOD, goldenTracks("p0", gapSpans)},
		{"vod-first-missing", single, ModeVOD, goldenTracks("p0", nos(3, 10))},
		{"vod-multi-period", multi, ModeVOD, multiTracks},
		{"vod-multi-period-trimmed", multi, ModeVOD, trimmedTracks},
		{"vod-period-missing-start", multi, ModeVOD, missingStart},
		{"vod-segment-list-origin", segmentList, ModeVOD, videoOnly(nos(1, 3))},
		{"live-segment-base-origin", segmentBase, ModeLive, videoOnly(nos(1, 10))},
		{"vod-segment-base-origin", segmentBase, ModeVOD, videoOnly(nos(1, 10))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := imdp.Parse([]byte(tc.origin))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			snap := publish(t, index.PublishAVBarrier, tc.tracks...)
			cfg := goldenConfig(tc.mode)
			if tc.name == "live-time-gap" {
				cfg.Window.Depth = time.Minute
			}
			out, err := Generate(p, snap, cfg)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			checkGolden(t, tc.name, out)
		})
	}

	// An HLS source is described from the index and rendered as DASH.
	hlsVariants := []hlsdesc.Variant{
		{RepID: "v0", Bandwidth: 1280000, Codecs: "avc1.4d401f,mp4a.40.2", Width: 1280, Height: 720},
		{RepID: "v1", Bandwidth: 640000, Codecs: "avc1.4d401e,mp4a.40.2", Width: 640, Height: 360},
	}
	for _, mode := range []struct {
		name string
		mode Mode
	}{{"live", ModeLive}, {"static-ingesting", ModeStaticIngesting}, {"vod", ModeVOD}} {
		t.Run("hls-source-"+mode.name, func(t *testing.T) {
			ci := cmafIndex(t, "0", []string{"v0", "v1"}, 6)
			commitAudioAS(t, ci, "0", "a0", 6)
			snap := ci.Snapshot()
			p := DescribeHLSTracks(hlsVariants, snap, HLSTrackOptions{
				ASID: "0", MediaType: imdp.MediaVideo, MimeType: "video/mp4",
				Audio: []hlsdesc.Rendition{{RepID: "a0"}}, AudioASID: "1",
				AvailabilityStartTime: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			})
			cfg := goldenConfig(mode.mode)
			cfg.Window = index.Window{Depth: 12 * time.Second, SafeEdge: 4 * time.Second}
			out, err := Generate(p, snap, cfg)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			checkGolden(t, "hls-source-"+mode.name, out)
		})
	}
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "nohole", name+".mpd")
	if *updateGoldens {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("manifest differs from %s:\n--- got\n%s\n--- want\n%s", path, got, want)
	}
}
