package dashingest

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	imdp "github.com/a840817a/sluice/internal/mpd"
)

// An MPD whose SegmentTemplate is a child of its Period is planned like the
// same MPD with the template written in every AdaptationSet: the same
// segments, with the same URLs, and the same inits.
func TestPlanMPDWithPeriodLevelTemplate(t *testing.T) {
	const mpdURL = "https://origin.example.com/live/manifest.mpd"
	const tmpl = `<SegmentTemplate timescale="1000" duration="2000" startNumber="5" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/seg-$Number$.m4s"/>`
	build := func(typ, periodLevel, asLevel string) string {
		root, period := `mediaPresentationDuration="PT4S"`, `<Period id="p0" duration="PT4S">`
		if typ == "dynamic" {
			root, period = `availabilityStartTime="2026-01-02T03:03:55Z" timeShiftBufferDepth="PT30S"`, `<Period id="p0" start="PT0S">`
		}
		return fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="%s" minBufferTime="PT2S" %s>%s%s
<AdaptationSet mimeType="video/mp4">%s<Representation id="v0" bandwidth="1"/><Representation id="v1" bandwidth="2"/></AdaptationSet>
<AdaptationSet mimeType="audio/mp4">%s<Representation id="a0" bandwidth="1"/></AdaptationSet>
</Period></MPD>`, typ, root, period, periodLevel, asLevel, asLevel)
	}
	for _, typ := range []string{"static", "dynamic"} {
		t.Run(typ, func(t *testing.T) {
			plans := make([]plan, 2)
			for i, raw := range []string{build(typ, tmpl, ""), build(typ, "", tmpl)} {
				p, err := imdp.Parse([]byte(raw))
				if err != nil {
					t.Fatal(err)
				}
				plans[i] = planMPD(planInput{mpd: p, mpdURL: mpdURL, channelID: "ch1", now: planNow})
			}
			atPeriod, atAS := plans[0], plans[1]
			if len(atAS.tasks) == 0 {
				t.Fatal("the AdaptationSet-level reference plans nothing")
			}
			if len(atPeriod.tasks) != len(atAS.tasks) {
				t.Fatalf("Period-level template plans %d tasks, AdaptationSet-level %d", len(atPeriod.tasks), len(atAS.tasks))
			}
			if !reflect.DeepEqual(atPeriod, atAS) {
				t.Errorf("plans differ:\nPeriod:        %+v\nAdaptationSet: %+v", atPeriod.tasks[0], atAS.tasks[0])
			}
			var urls []string
			for _, task := range atPeriod.tasks {
				if task.RepID == "v1" {
					urls = append(urls, task.URL)
				}
			}
			if typ == "static" {
				want := "https://origin.example.com/live/v1/seg-5.m4s,https://origin.example.com/live/v1/seg-6.m4s"
				if strings.Join(urls, ",") != want {
					t.Errorf("v1 URLs = %v, want %s", urls, want)
				}
			}
		})
	}
}
