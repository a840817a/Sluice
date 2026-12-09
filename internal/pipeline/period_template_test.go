package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/hlsout"
	"github.com/a840817a/sluice/internal/manifest"
	"github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// A channel whose origin writes its SegmentTemplate in the Period serves the
// same DASH and HLS as one whose origin writes it in the AdaptationSet.
func TestServeChannelWithPeriodLevelTemplate(t *testing.T) {
	const tmpl = `<SegmentTemplate timescale="1000" duration="2000" initialization="init.mp4" media="$Number$.m4s"/>`
	serve := func(periodLevel, asLevel string) (dash, hls string) {
		t.Helper()
		p, err := mpd.Parse([]byte(fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S">
  <Period id="p0">%s
    <AdaptationSet mimeType="video/mp4">%s
      <Representation id="v0" bandwidth="1"/>
    </AdaptationSet>
  </Period>
</MPD>`, periodLevel, asLevel)))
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
		d, err := manifest.Generate(p, ci.Snapshot(), manifest.GeneratorConfig{
			Mode: manifest.OutputMode(p.Type, false, false), ChannelID: "ch",
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(d), string(hlsout.Media(ci.Timeline("v0", []string{period.ID}), hlsout.MediaOptions{ChannelID: "ch", RepID: "v0", VOD: true}))
	}

	wantDash, wantHLS := serve("", tmpl)
	gotDash, gotHLS := serve(tmpl, "")
	if gotDash != wantDash {
		t.Errorf("DASH differs.\nPeriod level:\n%s\nAdaptationSet level:\n%s", gotDash, wantDash)
	}
	if gotHLS != wantHLS {
		t.Errorf("HLS differs.\nPeriod level:\n%s\nAdaptationSet level:\n%s", gotHLS, wantHLS)
	}
	if !strings.Contains(wantDash, `<S t="0" d="180000" r="2"`) || strings.Count(wantHLS, "#EXTINF:2.000000,") != 3 {
		t.Errorf("the reference serves neither three segments in DASH nor in HLS:\n%s\n%s", wantDash, wantHLS)
	}
}
