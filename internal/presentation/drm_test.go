package presentation

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

const drmTestWidevine = `<ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed" value="Widevine"/>`

// drmTestPeriod is a period of one video and one audio AdaptationSet, the
// video one carrying cps.
func drmTestPeriod(id, start, cps string) string {
	return `<Period id="` + id + `" start="` + start + `">
  <AdaptationSet mimeType="video/mp4" contentType="video">` + cps + `
    <Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
      <SegmentTemplate timescale="90000" duration="180000" startNumber="1" initialization="v0/init.mp4" media="v0/$Number$.m4s"/>
    </Representation>
  </AdaptationSet>
  <AdaptationSet mimeType="audio/mp4" contentType="audio">
    <Representation id="a0" bandwidth="128000" codecs="mp4a.40.2">
      <SegmentTemplate timescale="48000" duration="96000" startNumber="1" initialization="a0/init.mp4" media="a0/$Number$.m4s"/>
    </Representation>
  </AdaptationSet>
</Period>`
}

// drmTestIndex publishes segments 1-12 of v0 and a0 in periods p0 and p1,
// except the video numbers holes names for a period.
func drmTestIndex(t *testing.T, holes map[string]bool) *index.ChannelIndex {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	for _, period := range []string{"p0", "p1"} {
		for _, tr := range []struct {
			as, rep, media string
			timescale      uint32
			dur            int64
		}{{"0", "v0", index.MediaVideo, 90000, 180000}, {"1", "a0", index.MediaAudio, 48000, 96000}} {
			ref := index.RepRef{PeriodID: period, ASID: tr.as, RepID: tr.rep, MediaType: tr.media}
			var segs []index.SegmentState
			for n := uint64(1); n <= 12; n++ {
				if holes[period] && tr.media == index.MediaVideo && n >= 4 && n <= 6 {
					continue
				}
				start := 1000*int64(tr.timescale) + int64(n-1)*tr.dur
				segs = append(segs, index.SegmentState{SegNo: n, StartPTS: start, EndPTS: start + tr.dur, Timescale: tr.timescale,
					Path: "/d/" + period + "/" + tr.rep + "/" + strconv.FormatUint(n, 10) + ".m4s"})
			}
			indextest.Publish(t, ci, indextest.Segs(ref, segs...)...)
		}
	}
	return ci
}

// What health reports is what the served manifest signals, also when a hole
// in the video numbers cuts the protected period out of it: live keeps the
// newest run of numbers and drops the periods before the holed one, a VOD
// keeps the oldest and drops those after it.
func TestDRMFollowsWhatTheManifestLists(t *testing.T) {
	g := testGenerator()
	wv := regexp.MustCompile(`schemeIdUri="urn:uuid:edef8ba9`)
	for _, c := range []struct {
		name       string
		vod        bool
		protected  string // the period whose video carries Widevine
		holed      string // the period whose video has a hole
		wantServed bool
	}{
		{"live, protected p0 cut off by a hole in p1", false, "p0", "p1", false},
		{"live, protected p1 holding the hole", false, "p1", "p1", true},
		{"live, protected p1 after a hole in p0", false, "p1", "p0", true},
		{"vod, protected p1 cut off by a hole in p0", true, "p1", "p0", false},
		{"vod, protected p0 holding the hole", true, "p0", "p0", true},
		{"vod, protected p0 before a hole in p1", true, "p0", "p1", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			cps := map[string]string{c.protected: drmTestWidevine}
			typ := "dynamic"
			if c.vod {
				typ = "static"
			}
			mpd := `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="` + typ +
				`" availabilityStartTime="2026-01-01T00:00:00Z" minimumUpdatePeriod="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">` +
				drmTestPeriod("p0", "PT0S", cps["p0"]) + drmTestPeriod("p1", "PT40S", cps["p1"]) + `</MPD>`
			p, err := imdp.Parse([]byte(mpd))
			if err != nil {
				t.Fatal(err)
			}
			ch := Channel{ID: "c1", Index: drmTestIndex(t, map[string]bool{c.holed: true}), ParsedMPD: p,
				VOD: c.vod, KeepAll: true, PlayReady: true, Widevine: true,
				Tracks: Tracks{ServesDASH: true}}
			out, err := g.DASHNow(ch)
			if err != nil {
				t.Fatal(err)
			}
			served := wv.Match(out)
			if served != c.wantServed {
				t.Fatalf("manifest lists Widevine %v, want %v (the fixture does not cut as meant):\n%s", served, c.wantServed, out)
			}
			if pr, gotWV := g.DRM(ch); pr || gotWV != served {
				t.Errorf("DRM = playready %v widevine %v, want false %v:\n%s", pr, gotWV, served, strings.TrimSpace(string(out)))
			}
		})
	}
}
