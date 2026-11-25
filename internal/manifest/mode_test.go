package manifest

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

func TestOutputMode(t *testing.T) {
	for _, tc := range []struct {
		name           string
		origType       imdp.PresentationType
		vod, ingesting bool
		want           Mode
	}{
		{"dynamic origin", imdp.PresentationDynamic, false, false, ModeLive},
		{"static origin", imdp.PresentationStatic, false, false, ModeStatic},
		{"static origin downloading", imdp.PresentationStatic, false, true, ModeStaticIngesting},
		{"dynamic source downloading", imdp.PresentationDynamic, false, true, ModeStaticIngesting},
		{"vod from a dynamic origin", imdp.PresentationDynamic, true, false, ModeVOD},
		{"vod from a static origin", imdp.PresentationStatic, true, false, ModeVOD},
		{"vod beats a download in progress", imdp.PresentationStatic, true, true, ModeVOD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := OutputMode(tc.origType, tc.vod, tc.ingesting); got != tc.want {
				t.Errorf("OutputMode = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGenerateRejectsAnUnsetMode(t *testing.T) {
	p := testMPD(t)
	_, err := Generate(p, index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}).Snapshot(), GeneratorConfig{ChannelID: "ch1"})
	if err == nil || !strings.Contains(err.Error(), "no output mode") {
		t.Fatalf("Generate with no Mode: err = %v, want a no-output-mode error", err)
	}
}

const templateOrigin = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
     mediaPresentationDuration="PT12S" minBufferTime="PT2S"
     profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0">
    <AdaptationSet id="1" mimeType="video/mp4" contentType="video">
      <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
        <SegmentTemplate timescale="90000" duration="360000" startNumber="1"
            media="$Number$.m4s" initialization="init.mp4"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

// Whatever the mode, a Representation with published segments gets a timeline
// of them; the mode decides the MPD type, the duration it announces, and
// whether the live window applies.
func TestEveryModeRendersPublishedSegments(t *testing.T) {
	// Nine 4 s segments: 0-36 s. The window reaches 12 s back from a 4 s safe edge.
	snap := publishedIndex(t, 90000, 360000, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	p, err := imdp.Parse([]byte(templateOrigin))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	for _, tc := range []struct {
		name     string
		mode     Mode
		typ      string
		duration string // "" means no mediaPresentationDuration
		first    string // t of the first timeline entry
	}{
		{"live", ModeLive, "dynamic", "", "1800000"},
		{"static ingesting", ModeStaticIngesting, "dynamic", "", "0"},
		{"static", ModeStatic, "static", "PT12S", "0"},
		{"vod", ModeVOD, "static", "PT36S", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Generate(p, snap, GeneratorConfig{
				Mode:              tc.mode,
				GatewayBaseURL:    "https://gw.example.com",
				ChannelID:         "ch1",
				Window:            index.Window{Depth: 12 * time.Second, SafeEdge: 4 * time.Second},
				StaticIngestStart: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			xml := string(out)

			if !strings.Contains(xml, `type="`+tc.typ+`"`) {
				t.Errorf("want type=%q:\n%s", tc.typ, xml)
			}
			dur := regexp.MustCompile(`mediaPresentationDuration="([^"]*)"`).FindStringSubmatch(xml)
			switch {
			case tc.duration == "" && dur != nil:
				t.Errorf("mediaPresentationDuration = %q, want none", dur[1])
			case tc.duration != "" && (dur == nil || dur[1] != tc.duration):
				t.Errorf("mediaPresentationDuration = %v, want %q", dur, tc.duration)
			}
			if tc.mode == ModeStaticIngesting {
				if got := regexp.MustCompile(`timeShiftBufferDepth="([^"]*)"`).FindStringSubmatch(xml); got == nil || got[1] != "PT86400S" {
					t.Errorf("timeShiftBufferDepth = %v, want PT86400S", got)
				}
				if got := regexp.MustCompile(`availabilityStartTime="([^"]*)"`).FindStringSubmatch(xml); got == nil || !strings.HasPrefix(got[1], "2026-01-01T00:00:00") {
					t.Errorf("availabilityStartTime = %v, want StaticIngestStart", got)
				}
			}
			first := regexp.MustCompile(`<S [^>]*t="(\d+)"`).FindStringSubmatch(xml)
			if first == nil || first[1] != tc.first {
				t.Errorf("first timeline entry t = %v, want %q:\n%s", first, tc.first, xml)
			}
		})
	}
}
