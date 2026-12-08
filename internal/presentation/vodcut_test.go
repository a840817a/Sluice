package presentation

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

func vodCutPeriod(id, start string) string {
	return `<Period id="` + id + `" start="` + start + `">
  <AdaptationSet mimeType="video/mp4" contentType="video"><Representation id="v0" bandwidth="800000" codecs="avc1.64001f" width="640" height="360">
    <SegmentTemplate timescale="90000" duration="180000" startNumber="1" initialization="v0/init.mp4" media="v0/$Number$.m4s"/></Representation></AdaptationSet>
  <AdaptationSet mimeType="audio/mp4" contentType="audio"><Representation id="a0" bandwidth="128000" codecs="mp4a.40.2">
    <SegmentTemplate timescale="48000" duration="96000" startNumber="1" initialization="a0/init.mp4" media="a0/$Number$.m4s"/></Representation></AdaptationSet>
  <AdaptationSet mimeType="application/mp4" contentType="text" lang="en"><Representation id="t0" bandwidth="1000" codecs="wvtt">
    <SegmentTemplate timescale="1000" duration="2000" startNumber="1" initialization="t0/init.mp4" media="t0/$Number$.m4s"/></Representation></AdaptationSet>
</Period>`
}

// numbers is the segment numbers lo..hi, as the pairs lo, hi, lo, hi...
func numbers(pairs ...int) []int {
	var out []int
	for i := 0; i+1 < len(pairs); i += 2 {
		for n := pairs[i]; n <= pairs[i+1]; n++ {
			out = append(out, n)
		}
	}
	return out
}

// vodCutChannel is a clear DASH VOD whose periods hold the given segment
// numbers of each Representation, every segment 2 s long. The parser numbers
// AdaptationSets by position, so video is "0", audio "1" and text "2".
func vodCutChannel(t *testing.T, held map[string][]int, periods ...string) (Channel, index.Snapshot) {
	t.Helper()
	return vodCutChannelUntimed(t, held, "", periods...)
}

// vodCutChannelUntimed is vodCutChannel whose Representation untimed (by id)
// has segments that carry no timescale and no end.
func vodCutChannelUntimed(t *testing.T, held map[string][]int, untimed string, periods ...string) (Channel, index.Snapshot) {
	t.Helper()
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT20S" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011">`)
	for i, p := range periods {
		doc.WriteString(vodCutPeriod(p, "PT"+strconv.Itoa(i*10)+"S"))
	}
	doc.WriteString(`</MPD>`)
	p, err := imdp.Parse([]byte(doc.String()))
	if err != nil {
		t.Fatal(err)
	}

	type rep struct {
		as, id, media string
		timescale     int64
	}
	reps := []rep{{"0", "v0", index.MediaVideo, 90000}, {"1", "a0", index.MediaAudio, 48000}, {"2", "t0", index.MediaText, 1000}}
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	for _, period := range periods {
		for _, r := range reps {
			ref := index.RepRef{PeriodID: period, ASID: r.as, RepID: r.id, MediaType: r.media}
			var states []index.SegmentState
			for _, n := range held[period+"/"+r.id] {
				start := 1000*r.timescale + int64(n-1)*2*r.timescale
				states = append(states, index.SegmentState{
					SegNo: uint64(n), StartPTS: start, EndPTS: start + 2*r.timescale, Timescale: uint32(r.timescale),
					Path: "/d/" + period + "/" + r.id + "/" + strconv.Itoa(n) + ".m4s", InitPath: "/d/init.mp4",
				})
			}
			if r.id == untimed {
				for i := range states {
					states[i].EndPTS, states[i].Timescale = 0, 0
				}
			}
			indextest.Publish(t, ci, indextest.Segs(ref, states...)...)
		}
	}
	ch := Channel{ID: "c1", Index: ci, ParsedMPD: p, Tracks: TracksFromMPD(p), VOD: true, KeepAll: true}
	return ch, ci.Snapshot()
}

func allHeld(period string, v, a, tx []int) map[string][]int {
	return map[string][]int{period + "/v0": v, period + "/a0": a, period + "/t0": tx}
}

// A VOD whose stored audio or video has a hole is cut short, and VODCuts says
// where for each output, with the numbers the generators use. Text does not
// cut anything, and neither does a VOD with no hole or a channel that is not
// VOD.
func TestVODCuts(t *testing.T) {
	const tail = ": segments stored after a hole in the segment numbers are not served"
	all := numbers(1, 9)
	merge := func(maps ...map[string][]int) map[string][]int {
		out := map[string][]int{}
		for _, m := range maps {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}

	for _, tc := range []struct {
		name    string
		held    map[string][]int
		periods []string
		notVOD  bool
		want    []string
	}{
		{"hole in video", allHeld("p0", numbers(1, 3, 7, 9), all, all), []string{"p0"}, false, []string{
			`DASH manifest ends 6s into the VOD, in period "p0"` + tail,
			`HLS playlist of v0 ends 6s into the VOD, in period "p0"` + tail,
		}},
		{"hole in audio only", allHeld("p0", all, numbers(1, 4, 8, 9), all), []string{"p0"}, false, []string{
			`DASH manifest ends 8s into the VOD, in period "p0"` + tail,
			`HLS playlist of a0 ends 8s into the VOD, in period "p0"` + tail,
		}},
		{"hole in a later period", merge(allHeld("p0", numbers(1, 5), numbers(1, 5), numbers(1, 5)),
			allHeld("p1", numbers(1, 2, 4, 5), numbers(1, 2, 4, 5), all)), []string{"p0", "p1"}, false, []string{
			`DASH manifest ends 14s into the VOD, in period "p1"` + tail,
			`HLS playlists of v0, a0 end 14s into the VOD, in period "p1"` + tail,
		}},
		{"hole in text only", allHeld("p0", all, all, numbers(1, 3, 7, 9)), []string{"p0"}, false, nil},
		{"no hole", allHeld("p0", all, all, all), []string{"p0"}, false, nil},
		{"hole but not a VOD", allHeld("p0", numbers(1, 3, 7, 9), all, all), []string{"p0"}, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch, snap := vodCutChannel(t, tc.held, tc.periods...)
			ch.VOD = !tc.notVOD
			got := testGenerator().VODCuts(ch, snap)
			if !slices.Equal(got, tc.want) {
				t.Errorf("VODCuts =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

// A Representation whose segments carry no time says nothing of where
// playback ends: DASH does not cut by it, and an HLS playlist that is cut by
// its hole is not reported either, rather than as ending 0s in.
func TestVODCutsSayNothingOfAnUntimedHole(t *testing.T) {
	all := numbers(1, 9)
	ch, snap := vodCutChannelUntimed(t, allHeld("p0", numbers(1, 3, 7, 9), all, all), "v0", "p0")
	if got := testGenerator().VODCuts(ch, snap); len(got) != 0 {
		t.Errorf("VODCuts = %q, want none for a hole in an untimed video", got)
	}
}

// What VODCuts says of the DASH manifest is what Generator.DASH serves, and
// what it says of an HLS playlist is what Generator.Media serves.
func TestVODCutsEndWhereTheOutputsEnd(t *testing.T) {
	ch, snap := vodCutChannel(t, allHeld("p0", numbers(1, 3, 7, 9), numbers(1, 9), numbers(1, 9)), "p0")
	g := testGenerator()
	mpd, err := g.DASH(ch, snap)
	if err != nil {
		t.Fatal(err)
	}
	if got := attr(t, mpd, "mediaPresentationDuration"); got != "PT6S" {
		t.Errorf("served mediaPresentationDuration = %s, want PT6S", got)
	}
	pl, err := g.Media(ch, "v0")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(pl), "#EXTINF"); n != 3 {
		t.Errorf("served v0 playlist lists %d segments, want 3 (6s):\n%s", n, pl)
	}
	pl, err = g.Media(ch, "a0")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(pl), "#EXTINF"); n != 9 {
		t.Errorf("served a0 playlist lists %d segments, want 9:\n%s", n, pl)
	}
}
