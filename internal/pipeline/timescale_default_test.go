package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/hlsout"
	"github.com/a840817a/sluice/internal/manifest"
	"github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// A segment of a SegmentTemplate that omits @timescale (default 1) is stored
// with an end: its template duration, in seconds, converted to the track's
// timescale from the init.
func TestStoreSegmentOfTemplateWithoutTimescale(t *testing.T) {
	p, err := mpd.Parse([]byte(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT4S" minBufferTime="PT2S">
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate initialization="init.mp4" media="$Time$.m4s">
          <SegmentTimeline><S t="2" d="2"/></SegmentTimeline>
        </SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`))
	if err != nil {
		t.Fatal(err)
	}
	period := p.Periods[0]
	as := period.AdaptationSets[0]
	segs, _ := p.Addressing("http://o/m.mpd", period, as, as.Representations[0]).Segments(time.Now())
	if len(segs) != 1 {
		t.Fatalf("Segments = %+v, want one", segs)
	}

	in, ci, dir := newTestIntake(t)
	task := videoTask(segs[0].Number, queue.FormatFMP4)
	task.Duration, task.Timescale = segs[0].Duration, segs[0].Timescale
	if err := store.Write(location(dir, task).InitPath(), fmp4Init(90000)); err != nil {
		t.Fatal(err)
	}
	if out := in.Store(context.Background(), task, fmp4Segment(180000)); !out.Stored {
		t.Fatalf("Outcome = %+v, want stored", out)
	}
	seg := onlySegment(t, ci, task)
	if seg.Timescale != 90000 || seg.StartPTS != 180000 || seg.EndPTS != 360000 {
		t.Errorf("timing = %d..%d @%d, want 180000..360000 @90000", seg.StartPTS, seg.EndPTS, seg.Timescale)
	}
}

// What a SegmentTemplate without @timescale stores is served with its real
// durations: in the DASH SegmentTimeline and in the HLS EXTINF lines.
func TestServeSegmentsOfTemplateWithoutTimescale(t *testing.T) {
	p, err := mpd.Parse([]byte(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S">
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">
        <SegmentTemplate initialization="init.mp4" media="$Time$.m4s"><SegmentTimeline><S t="0" d="2" r="2"/></SegmentTimeline></SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`))
	if err != nil {
		t.Fatal(err)
	}
	period := p.Periods[0]
	as := period.AdaptationSets[0]
	segs, _ := p.Addressing("http://o/m.mpd", period, as, as.Representations[0]).Segments(time.Now())
	if len(segs) != 3 {
		t.Fatalf("Segments = %+v, want three", segs)
	}

	in, ci, dir := newTestIntake(t)
	for i, s := range segs {
		task := videoTask(s.Number, queue.FormatFMP4)
		task.PeriodID = period.ID
		task.Duration, task.Timescale = s.Duration, s.Timescale
		if i == 0 {
			if err := store.Write(location(dir, task).InitPath(), fmp4Init(90000)); err != nil {
				t.Fatal(err)
			}
		}
		if out := in.Store(context.Background(), task, fmp4Segment(uint64(i)*180000)); !out.Stored {
			t.Fatalf("segment %d: Outcome = %+v, want stored", s.Number, out)
		}
	}

	dash, err := manifest.Generate(p, ci.Snapshot(), manifest.GeneratorConfig{
		Mode: manifest.OutputMode(p.Type, false, false), ChannelID: "ch",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dash), `<S t="0" d="180000" r="2"`) {
		t.Errorf("DASH SegmentTimeline is not three segments of 180000 @90000:\n%s", dash)
	}

	hls := string(hlsout.Media(ci.Timeline("v0", []string{period.ID}), hlsout.MediaOptions{ChannelID: "ch", RepID: "v0", VOD: true}))
	if n := strings.Count(hls, "#EXTINF:2.000000,"); n != 3 || !strings.Contains(hls, "#EXT-X-TARGETDURATION:2\n") {
		t.Errorf("HLS playlist has %d EXTINF of 2 s, want 3 and a target duration of 2:\n%s", n, hls)
	}
}
