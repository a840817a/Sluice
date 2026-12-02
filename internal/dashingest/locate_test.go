package dashingest

import (
	"testing"
	"time"

	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
	"github.com/a840817a/sluice/internal/store"
)

// A planned task carries the MPD time $Time$ addressing names it by, which
// is what a withheld segment is recorded with so Locate can name it again.
func TestPlanCarriesSegmentTime(t *testing.T) {
	p, err := imdp.Parse([]byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S">
<Period id="p0"><AdaptationSet mimeType="video/mp4"><SegmentTemplate timescale="10" media="t$Time$.m4s"><SegmentTimeline><S t="100" d="20" r="2"/></SegmentTimeline></SegmentTemplate>
<Representation id="v0" bandwidth="1"/></AdaptationSet></Period></MPD>`))
	if err != nil {
		t.Fatal(err)
	}
	pl := planMPD(planInput{mpd: p, mpdURL: "https://o.test/m.mpd", channelID: "ch"})
	var got []uint64
	for _, task := range pl.tasks {
		got = append(got, task.Time)
	}
	if len(got) != 3 || got[0] != 100 || got[1] != 120 || got[2] != 140 {
		t.Errorf("task times = %v, want 100, 120, 140", got)
	}
}

// A segment of a period the last MPD still lists, whose SegmentList has
// slid past it since, is located from the copy saved for the period. A
// SegmentBase segment keeps the timescale its index gave its duration in,
// not the MPD's.
func TestLocateFallsBackAndKeepsTheRecordedTimescale(t *testing.T) {
	dataDir := t.TempDir()
	saved := []byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="2026-01-01T00:00:00Z">
<Period id="p" start="PT0S"><AdaptationSet mimeType="video/mp4"><Representation id="v" bandwidth="1">
<SegmentList timescale="1" duration="2" startNumber="1"><SegmentURL media="s1.m4s"/><SegmentURL media="s2.m4s"/></SegmentList>
</Representation></AdaptationSet></Period></MPD>`)
	if err := store.Write(store.PeriodOriginMPDPath(dataDir, "ch", "p"), saved); err != nil {
		t.Fatal(err)
	}
	final, err := imdp.Parse([]byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="2026-01-01T00:00:00Z">
<Period id="p" start="PT0S"><AdaptationSet mimeType="video/mp4"><Representation id="v" bandwidth="1">
<SegmentList timescale="1" duration="2" startNumber="9"><SegmentURL media="s9.m4s"/></SegmentList>
</Representation></AdaptationSet>
<AdaptationSet mimeType="audio/mp4"><Representation id="b" bandwidth="1"><BaseURL>b.mp4</BaseURL>
<SegmentBase timescale="1000" indexRange="100-199"><Initialization range="0-99"/></SegmentBase>
</Representation></AdaptationSet></Period></MPD>`))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDescription(dataDir, "ch", nil)
	d.Accept(nil, final, nil, time.Now())
	located, unlocated := d.Locate("https://o.test/m.mpd", []*queue.SegmentTask{
		{ChannelID: "ch", PeriodID: "p", ASID: "0", RepID: "v", SegNo: 2},
		{ChannelID: "ch", PeriodID: "p", ASID: "1", RepID: "b", SegNo: 3, Duration: 180000, Timescale: 90000, RangeStart: 500, RangeEnd: 599},
	})
	if len(located) != 2 || len(unlocated) != 0 {
		t.Fatalf("located %+v, unlocated %+v; want both located", located, unlocated)
	}
	if v := located[0]; v.URL != "https://o.test/s2.m4s" {
		t.Errorf("slid SegmentList segment 2 at %q, want s2.m4s from the saved copy", v.URL)
	}
	if b := located[1]; b.Timescale != 90000 || b.Duration != 180000 || b.URL != "https://o.test/b.mp4" || b.RangeStart != 500 {
		t.Errorf("SegmentBase segment = %+v, want timescale 90000 as recorded", b)
	}
}

// Locate builds a fetchable task for a recorded segment from the MPD that
// described its period, whether the last MPD lists it or only the copy
// saved in its directory does, and with no deadline, whatever the clock
// says of a dynamic MPD's window. What no MPD describes is unlocated.
func TestLocateRebuildsRecordedSegments(t *testing.T) {
	dataDir := t.TempDir()
	// Period "old" left the origin's MPD; its saved copy names its segments
	// by $Time$.
	saved := []byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="2026-01-01T00:00:00Z">
<Period id="old" start="PT0S"><AdaptationSet mimeType="audio/mp4"><SegmentTemplate timescale="10" initialization="$RepresentationID$/i.mp4" media="$RepresentationID$/t$Time$.m4s"><SegmentTimeline><S t="0" d="20" r="9"/></SegmentTimeline></SegmentTemplate>
<Representation id="a" bandwidth="1"/></AdaptationSet></Period></MPD>`)
	if err := store.Write(store.PeriodOriginMPDPath(dataDir, "ch", "old"), saved); err != nil {
		t.Fatal(err)
	}
	// The last MPD is dynamic with a 4 s window that has long moved past
	// segment 1.
	final, err := imdp.Parse([]byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="2000-01-01T00:00:00Z" timeShiftBufferDepth="PT4S">
<BaseURL>https://cdn1.test/</BaseURL><BaseURL>https://cdn2.test/</BaseURL>
<Period id="new" start="PT0S"><AdaptationSet mimeType="video/mp4"><SegmentTemplate timescale="1" duration="2" startNumber="1" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Number$.m4s"/>
<Representation id="v0" bandwidth="1"/><Representation id="v1" bandwidth="2"/></AdaptationSet></Period></MPD>`))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDescription(dataDir, "ch", nil)
	d.Accept(nil, final, nil, time.Now())

	// A deadline a recorded task carries is not taken over either: one that
	// passed long ago would drop the fetch before it starts.
	recorded := []*queue.SegmentTask{
		{ChannelID: "ch", PeriodID: "new", ASID: "0", RepID: "v1", MediaType: "video", SegNo: 1, Deadline: time.Now().Add(-time.Hour)},
		{ChannelID: "ch", PeriodID: "old", ASID: "0", RepID: "a", MediaType: "audio", SegNo: 4, Duration: 20, DASHFields: queue.DASHFields{Time: 60}},
		{ChannelID: "ch", PeriodID: "new", ASID: "0", RepID: "gone", MediaType: "video", SegNo: 1},
		{ChannelID: "ch", PeriodID: "nowhere", ASID: "0", RepID: "v0", MediaType: "video", SegNo: 1},
	}
	located, unlocated := d.Locate("https://origin.test/live/manifest.mpd", recorded)
	if len(located) != 2 || len(unlocated) != 2 || unlocated[0] != recorded[2] || unlocated[1] != recorded[3] {
		t.Fatalf("located %d, unlocated %+v; want the first two located", len(located), unlocated)
	}
	v1, a := located[0], located[1]
	if v1.URL != "https://cdn1.test/v1/1.m4s" || len(v1.FallbackURLs) != 1 || v1.FallbackURLs[0] != "https://cdn2.test/v1/1.m4s" ||
		v1.InitURL != "https://cdn1.test/v1/init.mp4" || v1.Duration != 2 || v1.Timescale != 1 || v1.MediaType != "video" {
		t.Errorf("v1 segment 1 = %+v", v1)
	}
	if len(v1.ASInits) != 2 || v1.ASInits[0].RepID != "v0" || v1.ASInits[1].RepID != "v1" {
		t.Errorf("v1 ASInits = %+v, want v0 and v1", v1.ASInits)
	}
	if a.URL != "https://cdn1.test/a/t60.m4s" || a.Time != 60 || a.Duration != 20 || a.Timescale != 10 || a.Priority != 1 {
		t.Errorf("old a segment 4 = %+v, want t60.m4s from the saved copy", a)
	}
	for _, task := range located {
		if !task.Deadline.IsZero() {
			t.Errorf("%s has deadline %v, want none", task.Key(), task.Deadline)
		}
	}
}
