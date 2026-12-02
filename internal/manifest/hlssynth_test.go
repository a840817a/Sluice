package manifest

import (
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/hlsdesc"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

const cmafTimescale = 48000

// cmafIndex builds an index holding n published fMP4 segments per representation.
func cmafIndex(t testing.TB, periodID string, repIDs []string, n int) *index.ChannelIndex {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	ps := ci.Period(periodID)
	as := ps.AS("0")
	as.SetMediaType("video")
	for _, repID := range repIDs {
		for i := 0; i < n; i++ {
			indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: periodID, ASID: "0", RepID: repID}, index.SegmentState{
				SegNo:     uint64(i),
				StartPTS:  int64(i) * 4 * cmafTimescale,
				EndPTS:    int64(i+1) * 4 * cmafTimescale,
				Timescale: cmafTimescale,
				Path:      "/data/ch1/periods/" + periodID + "/video_0/" + repID + "/x.m4s",
				InitPath:  "/data/ch1/periods/" + periodID + "/video_0/" + repID + "/init.mp4",
			})...)
		}
	}
	return ci
}

func synthOpts() HLSTrackOptions {
	return HLSTrackOptions{
		ASID:                  "0",
		MediaType:             imdp.MediaVideo,
		MimeType:              "video/mp4",
		AvailabilityStartTime: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func testVariants() []hlsdesc.Variant {
	return []hlsdesc.Variant{
		{RepID: "v0", Bandwidth: 1280000, Codecs: "avc1.4d401f,mp4a.40.2", Width: 1280, Height: 720},
		{RepID: "v1", Bandwidth: 640000, Codecs: "avc1.4d401e,mp4a.40.2", Width: 640, Height: 360},
	}
}

func TestDescribeHLSTracksShape(t *testing.T) {
	ci := cmafIndex(t, "0", []string{"v0", "v1"}, 3)
	p := DescribeHLSTracks(testVariants(), ci.Snapshot(), synthOpts())
	if p == nil {
		t.Fatal("DescribeHLSTracks returned nil")
	}

	// What the manifest is and how it updates is Generate's to decide from its
	// Mode and window; the description holds only tracks and the anchor.
	if p.Type != "" || p.MinimumUpdatePeriod != 0 || p.TimeShiftBufferDepth != 0 {
		t.Errorf("Type = %v, MUP = %v, TSBD = %v, want none of them", p.Type, p.MinimumUpdatePeriod, p.TimeShiftBufferDepth)
	}
	if p.AvailabilityStartTime.IsZero() {
		t.Error("description has no availabilityStartTime")
	}
	if len(p.Periods) != 1 {
		t.Fatalf("len(Periods) = %d, want 1", len(p.Periods))
	}
	as := p.Periods[0].AdaptationSets[0]
	if as.ID != "0" || as.MediaType != imdp.MediaVideo || as.MimeType != "video/mp4" {
		t.Errorf("AdaptationSet = %+v", as)
	}
	if len(as.Representations) != 2 {
		t.Fatalf("len(Representations) = %d, want 2", len(as.Representations))
	}

	r := as.Representations[0]
	if r.ID != "v0" || r.Bandwidth != 1280000 || r.Width != 1280 || r.Height != 720 {
		t.Errorf("representation = %+v", r)
	}
	if r.Codecs != "avc1.4d401f,mp4a.40.2" {
		t.Errorf("Codecs = %q", r.Codecs)
	}
	// The timeline and its timescale come from the index when Generate
	// writes the manifest; the description addresses no segment itself.
	if r.SegTemplate != nil || r.SegList != nil || r.SegBase != nil {
		t.Errorf("representation carries addressing: %+v", r)
	}
}

func TestDescribeHLSTracksSkipsRepsWithNoSegments(t *testing.T) {
	// A variant discovered in the master playlist but not yet downloaded has no
	// timescale and nothing to put on a timeline; advertising it would send
	// players after segments that do not exist.
	ci := cmafIndex(t, "0", []string{"v0"}, 2)
	p := DescribeHLSTracks(testVariants(), ci.Snapshot(), synthOpts())
	if p == nil {
		t.Fatal("nil MPD")
	}
	reps := p.Periods[0].AdaptationSets[0].Representations
	if len(reps) != 1 || reps[0].ID != "v0" {
		t.Fatalf("representations = %+v, want only v0", reps)
	}
}

func TestDescribeHLSTracksNilWhenNothingPublished(t *testing.T) {
	if p := DescribeHLSTracks(testVariants(), index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}).Snapshot(), synthOpts()); p != nil {
		t.Errorf("expected nil for an empty index, got %+v", p)
	}
	if p := DescribeHLSTracks(nil, cmafIndex(t, "0", []string{"v0"}, 2).Snapshot(), synthOpts()); p != nil {
		t.Error("expected nil when there are no variants")
	}
}

func TestDescribeHLSTracksPeriodsAreStablyOrdered(t *testing.T) {
	// Origin resets create extra periods. Map iteration order must not leak
	// into the presentation, or the period order would change per request.
	ci := cmafIndex(t, "0", []string{"v0"}, 2)
	for _, pid := range []string{"2", "1"} {
		ps := ci.Period(pid)
		as := ps.AS("0")
		as.SetMediaType("video")
		indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: pid, ASID: "0", RepID: "v0"},
			index.SegmentState{SegNo: 0, EndPTS: 4 * cmafTimescale, Timescale: cmafTimescale})...)
	}

	for i := 0; i < 5; i++ {
		p := DescribeHLSTracks(testVariants()[:1], ci.Snapshot(), synthOpts())
		if p == nil {
			t.Fatal("nil MPD")
		}
		var got []string
		for _, per := range p.Periods {
			got = append(got, per.ID)
		}
		if strings.Join(got, ",") != "0,1,2" {
			t.Fatalf("period order = %v, want 0,1,2 on every call", got)
		}
	}
}

// TestSynthesizedMPDGeneratesPlayableManifest is the point of the whole
// exercise: the stand-in must drive the real generator to a manifest whose
// segment URLs and timeline are correct.
func TestSynthesizedMPDGeneratesPlayableManifest(t *testing.T) {
	ci := cmafIndex(t, "0", []string{"v0", "v1"}, 3)
	p := DescribeHLSTracks(testVariants(), ci.Snapshot(), synthOpts())

	out, err := Generate(p, ci.Snapshot(), GeneratorConfig{
		Mode:                        ModeLive,
		GatewayBaseURL:              "https://gw.example.com",
		ChannelID:                   "ch1",
		Window:                      index.Window{Depth: time.Hour},
		FallbackMinimumUpdatePeriod: 4 * time.Second,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	xml := string(out)

	for _, want := range []string{
		`type="dynamic"`,
		`mimeType="video/mp4"`,
		`bandwidth="1280000"`,
		`width="1280"`,
		`codecs="avc1.4d401f,mp4a.40.2"`,
		`v1/channels/ch1/segments/0/v0/$Number%09d$.m4s`,
		`v1/channels/ch1/init/0/v0.mp4`,
		`<SegmentTimeline>`,
		`timescale="48000"`,
	} {
		if !strings.Contains(xml, want) {
			t.Errorf("generated MPD missing %q:\n%s", want, xml)
		}
	}
	// Both representations must be present.
	if !strings.Contains(xml, `segments/0/v1/`) {
		t.Errorf("second representation missing:\n%s", xml)
	}
	// A 4 s segment at timescale 48000 is 192000 ticks.
	if !strings.Contains(xml, `d="192000"`) {
		t.Errorf("timeline duration not derived from the index:\n%s", xml)
	}
}

// commitAudioAS puts n published audio segments into AS "1" of an existing index.
func commitAudioAS(t testing.TB, ci *index.ChannelIndex, periodID, repID string, n int) {
	t.Helper()
	ps := ci.Period(periodID)
	as := ps.AS("1")
	as.SetMediaType("audio")
	for i := 0; i < n; i++ {
		indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: periodID, ASID: "1", RepID: repID}, index.SegmentState{
			SegNo:     uint64(i),
			StartPTS:  int64(i) * 4 * cmafTimescale,
			EndPTS:    int64(i+1) * 4 * cmafTimescale,
			Timescale: cmafTimescale,
			Path:      "a.m4s",
			InitPath:  "ainit.mp4",
		})...)
	}
}

func TestDescribeHLSTracksDemuxedAudio(t *testing.T) {
	ci := cmafIndex(t, "0", []string{"v0"}, 2)
	commitAudioAS(t, ci, "0", "a0", 2)

	p := DescribeHLSTracks(
		[]hlsdesc.Variant{{RepID: "v0", Bandwidth: 800000, Codecs: "avc1.42c01e,mp4a.40.2", Width: 640, Height: 360}},
		ci.Snapshot(),
		HLSTrackOptions{
			ASID: "0", MediaType: imdp.MediaVideo, MimeType: "video/mp4",
			Audio: []hlsdesc.Rendition{{RepID: "a0"}}, AudioASID: "1",
		},
	)
	if p == nil || len(p.Periods) != 1 {
		t.Fatalf("periods = %v", p)
	}
	sets := p.Periods[0].AdaptationSets
	if len(sets) != 2 {
		t.Fatalf("AdaptationSets = %d, want 2 (video+audio)", len(sets))
	}
	video, audio := sets[0], sets[1]
	if video.MediaType != imdp.MediaVideo || audio.MediaType != imdp.MediaAudio {
		t.Fatalf("AS types = %v,%v", video.MediaType, audio.MediaType)
	}
	if audio.MimeType != "audio/mp4" {
		t.Errorf("audio mime = %q", audio.MimeType)
	}
	// Codecs must be split: video keeps avc1, audio keeps mp4a.
	if got := video.Representations[0].Codecs; got != "avc1.42c01e" {
		t.Errorf("video codecs = %q, want just avc1", got)
	}
	if got := audio.Representations[0].Codecs; got != "mp4a.40.2" {
		t.Errorf("audio codecs = %q, want just mp4a", got)
	}
}

func TestDescribeHLSTracksMuxedKeepsFullCodecs(t *testing.T) {
	// No audio renditions: the (muxed) variant keeps its full CODECS.
	ci := cmafIndex(t, "0", []string{"v0"}, 1)
	p := DescribeHLSTracks(
		[]hlsdesc.Variant{{RepID: "v0", Bandwidth: 1, Codecs: "avc1.42c01e,mp4a.40.2"}},
		ci.Snapshot(), HLSTrackOptions{ASID: "0", MediaType: imdp.MediaVideo, MimeType: "video/mp4"},
	)
	if n := len(p.Periods[0].AdaptationSets); n != 1 {
		t.Fatalf("muxed produced %d AS, want 1", n)
	}
	if got := p.Periods[0].AdaptationSets[0].Representations[0].Codecs; got != "avc1.42c01e,mp4a.40.2" {
		t.Errorf("muxed codecs = %q, want the full list", got)
	}
}

// Without CODECS (a media playlist given with no master playlist) the codecs
// come from each representation's own init; stated CODECS still win.
func TestDescribeHLSTracksNamesCodecsFromTheInitWithoutCODECS(t *testing.T) {
	inits := map[string]string{
		"/data/ch1/periods/0/video_0/v0/init.mp4": "avc1.64001E,mp4a.40.2", // muxed
		"/data/ch1/periods/0/video_0/v1/init.mp4": "avc1.64001F,mp4a.40.2",
		"ainit.mp4": "mp4a.40.5",
	}
	var asked []string
	opts := func(audio bool) HLSTrackOptions {
		o := HLSTrackOptions{ASID: "0", MediaType: imdp.MediaVideo, MimeType: "video/mp4",
			InitCodecs: func(p string) string { asked = append(asked, p); return inits[p] }}
		if audio {
			o.Audio, o.AudioASID = []hlsdesc.Rendition{{RepID: "a0"}}, "1"
		}
		return o
	}
	codecs := func(p *imdp.ParsedMPD) []string {
		var out []string
		for _, as := range p.Periods[0].AdaptationSets {
			for _, r := range as.Representations {
				out = append(out, r.ID+"="+r.Codecs)
			}
		}
		return out
	}

	t.Run("muxed", func(t *testing.T) {
		ci := cmafIndex(t, "0", []string{"v0", "v1"}, 1)
		vs := []hlsdesc.Variant{{RepID: "v0", Bandwidth: 2}, {RepID: "v1", Bandwidth: 1, Codecs: "avc1.4d401e,mp4a.40.2"}}
		asked = nil
		got := codecs(DescribeHLSTracks(vs, ci.Snapshot(), opts(false)))
		want := []string{"v0=avc1.64001E,mp4a.40.2", "v1=avc1.4d401e,mp4a.40.2"}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("codecs = %q, want %q", got, want)
		}
		if len(asked) != 1 {
			t.Errorf("inits read = %q, want only v0's: a variant with CODECS keeps them", asked)
		}
	})
	t.Run("demuxed", func(t *testing.T) {
		ci := cmafIndex(t, "0", []string{"v0"}, 1)
		commitAudioAS(t, ci, "0", "a0", 1)
		got := codecs(DescribeHLSTracks([]hlsdesc.Variant{{RepID: "v0", Bandwidth: 1}}, ci.Snapshot(), opts(true)))
		want := []string{"v0=avc1.64001E", "a0=mp4a.40.5"}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("codecs = %q, want %q", got, want)
		}
	})
	t.Run("an init it cannot name keeps the old default", func(t *testing.T) {
		ci := cmafIndex(t, "0", []string{"v9"}, 1)
		commitAudioAS(t, ci, "0", "a0", 1)
		o := opts(true)
		o.InitCodecs = func(string) string { return "" }
		got := codecs(DescribeHLSTracks([]hlsdesc.Variant{{RepID: "v9", Bandwidth: 1}}, ci.Snapshot(), o))
		want := []string{"v9=", "a0=mp4a.40.2"}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("codecs = %q, want %q", got, want)
		}
	})
}
