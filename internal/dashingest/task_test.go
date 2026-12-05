package dashingest

import (
	"fmt"
	"reflect"
	"testing"

	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// segmentTask fills every field of a task that addressing and the
// AdaptationSet decide, whatever the addressing scheme.
func TestSegmentTask(t *testing.T) {
	file, idxStart, idxEnd := segmentBaseFile(t, 1000, 2000)
	const mpdURL = "https://o.test/live/m.mpd"
	wrap := func(as string) string {
		return `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S">
<BaseURL>https://cdn1.test/</BaseURL><BaseURL>https://cdn2.test/</BaseURL>
<Period id="p0">` + as + `</Period></MPD>`
	}
	asInits := []queue.InitRef{{RepID: "x", InitURL: "https://cdn1.test/x/init.mp4", InitRangeStart: 5, InitRangeEnd: 9}}

	cases := []struct {
		name string
		mpd  string
		// pick returns the segment the case examines and the rep's init.
		pick func(a *imdp.Addressing) (imdp.Segment, imdp.Location)
		want queue.SegmentTask
	}{
		{
			name: "template",
			mpd: wrap(`<AdaptationSet mimeType="video/mp4"><SegmentTemplate timescale="10" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/t$Time$.m4s"><SegmentTimeline><S t="100" d="20" r="2"/></SegmentTimeline></SegmentTemplate>
<Representation id="v0" bandwidth="1"/></AdaptationSet>`),
			pick: func(a *imdp.Addressing) (imdp.Segment, imdp.Location) {
				segs, _ := a.Segments(planNow)
				init, _ := a.Init()
				return segs[1], init
			},
			want: queue.SegmentTask{
				ChannelID: "ch", PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: "video", SegNo: 2,
				URL: "https://cdn1.test/v0/t120.m4s", FallbackURLs: []string{"https://cdn2.test/v0/t120.m4s"},
				InitURL: "https://cdn1.test/v0/init.mp4", Duration: 20, Timescale: 10,
				DASHFields: queue.DASHFields{ASInits: asInits, Time: 120},
			},
		},
		{
			name: "list",
			mpd: wrap(`<AdaptationSet mimeType="audio/mp4"><Representation id="a0" bandwidth="1">
<SegmentList timescale="1" duration="2" startNumber="1"><Initialization sourceURL="a0/init.mp4" range="0-99"/><SegmentURL media="s1.m4s"/><SegmentURL media="s2.m4s" mediaRange="10-19"/></SegmentList>
</Representation></AdaptationSet>`),
			pick: func(a *imdp.Addressing) (imdp.Segment, imdp.Location) {
				segs, _ := a.Segments(planNow)
				init, _ := a.Init()
				return segs[1], init
			},
			want: queue.SegmentTask{
				ChannelID: "ch", PeriodID: "p0", ASID: "0", RepID: "a0", MediaType: "audio", SegNo: 2,
				URL: "https://cdn1.test/s2.m4s", FallbackURLs: []string{"https://cdn2.test/s2.m4s"},
				RangeStart: 10, RangeEnd: 19,
				InitURL: "https://cdn1.test/a0/init.mp4", InitRangeStart: 0, InitRangeEnd: 99,
				Duration: 2, Timescale: 1,
				DASHFields: queue.DASHFields{ASInits: asInits},
			},
		},
		{
			name: "SegmentBase",
			mpd: wrap(`<AdaptationSet mimeType="video/mp4"><Representation id="b0" bandwidth="1"><BaseURL>b0.mp4</BaseURL>
<SegmentBase timescale="90000" indexRange="` + fmt.Sprintf("%d-%d", idxStart, idxEnd) + `"/></Representation></AdaptationSet>`),
			pick: func(a *imdp.Addressing) (imdp.Segment, imdp.Location) {
				segs, err := a.IndexedSegments(sidxOf(file, idxStart, idxEnd))
				if err != nil {
					t.Fatal(err)
				}
				init, _ := a.Init()
				init.Range = imdp.ByteRange{Start: 0, End: sbInitSize - 1}
				return segs[1], init
			},
			want: queue.SegmentTask{
				ChannelID: "ch", PeriodID: "p0", ASID: "0", RepID: "b0", MediaType: "video", SegNo: 2,
				URL: "https://cdn1.test/b0.mp4", FallbackURLs: []string{"https://cdn2.test/b0.mp4"},
				RangeStart: idxEnd + 1 + 1000, RangeEnd: idxEnd + 1 + 2999,
				InitURL: "https://cdn1.test/b0.mp4", InitRangeStart: 0, InitRangeEnd: sbInitSize - 1,
				Duration: 90000, Timescale: 90000,
				DASHFields: queue.DASHFields{ASInits: asInits},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := parseMPD(t, c.mpd)
			period := p.Periods[0]
			as := period.AdaptationSets[0]
			rep := as.Representations[0]
			seg, init := c.pick(p.Addressing(mpdURL, period, as, rep))
			got := segmentTask("ch", period, as, rep, seg, init, asInits)
			want := c.want
			if !reflect.DeepEqual(*got, want) {
				t.Errorf("segmentTask =\n%+v\nwant\n%+v", *got, want)
			}
		})
	}
}
