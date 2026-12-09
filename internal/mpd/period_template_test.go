package mpd

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// ISO/IEC 23009-1 allows a SegmentTemplate, SegmentList or SegmentBase at
// Period, AdaptationSet and Representation level; a lower level inherits
// what it does not state, attribute by attribute. These tests are about the
// Period level, the one the others are inherited from.

// periodMPD is an MPD of type typ whose one Period holds two AdaptationSets
// of two Representations each (ids v0 v1 / a0 a1). periodLevel is placed in
// the Period, and asLevel in each AdaptationSet, before its Representations.
func periodMPD(typ, periodLevel, asLevel string) string {
	attrs := `mediaPresentationDuration="PT4S"`
	period := `<Period id="p0" duration="PT4S">`
	if typ == "dynamic" {
		attrs = `availabilityStartTime="2026-01-01T00:00:00Z" timeShiftBufferDepth="PT6S"`
		period = `<Period id="p0" start="PT0S">`
	}
	as := func(mime string, ids ...string) string {
		var b strings.Builder
		fmt.Fprintf(&b, `<AdaptationSet mimeType="%s">%s`, mime, asLevel)
		for _, id := range ids {
			fmt.Fprintf(&b, `<Representation id="%s" bandwidth="1"><BaseURL>%s/</BaseURL></Representation>`, id, id)
		}
		return b.String() + `</AdaptationSet>`
	}
	return fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="%s" minBufferTime="PT2S" %s>
%s%s%s%s</Period></MPD>`, typ, attrs, period, periodLevel, as("video/mp4", "v0", "v1"), as("audio/mp4", "a0", "a1"))
}

// addressingDump lists, for every Representation of raw, everything its
// Addressing says at addressingNow.
func addressingDump(t *testing.T, raw string) string {
	t.Helper()
	p := parseOrFail(t, raw)
	var b strings.Builder
	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			for _, rep := range as.Representations {
				a := p.Addressing(addressingMPDURL, period, as, rep)
				segs, trunc := a.Segments(addressingNow)
				init, hasInit := a.Init()
				idx, hasIdx := a.Index()
				high, hasHigh := a.HighestListed(addressingNow)
				fmt.Fprintf(&b, "%s/%s/%s scheme=%d timing=%+v init=%+v,%v index=%+v,%v high=%d,%v trunc=%v\n",
					period.ID, as.ID, rep.ID, a.Scheme(), a.Timing(), init, hasInit, idx, hasIdx, high, hasHigh, trunc)
				for _, s := range segs {
					fmt.Fprintf(&b, "  %+v\n", s)
				}
			}
		}
	}
	return b.String()
}

// The same MPD with the addressing written once in the Period and copied
// into every AdaptationSet is addressed identically.
func TestPeriodLevelAddressingEqualsAdaptationSetLevel(t *testing.T) {
	for _, tc := range []struct {
		name, typ, addressing string
		wantScheme            Scheme
		wantSegments          bool
	}{
		{"template duration, static", "static", `<SegmentTemplate timescale="1000" duration="2000" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Number$.m4s"/>`, SchemeTemplate, true},
		{"template duration, dynamic", "dynamic", `<SegmentTemplate timescale="1000" duration="2000" startNumber="7" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Number$.m4s"/>`, SchemeTemplate, true},
		{"template timeline, static", "static", `<SegmentTemplate timescale="1000" presentationTimeOffset="500" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Time$.m4s"><SegmentTimeline><S t="0" d="2000" r="1"/></SegmentTimeline></SegmentTemplate>`, SchemeTemplate, true},
		{"template timeline, dynamic", "dynamic", `<SegmentTemplate timescale="1000" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Time$.m4s"><SegmentTimeline><S t="0" d="2000" r="-1"/></SegmentTimeline></SegmentTemplate>`, SchemeTemplate, true},
		{"template without timescale", "static", `<SegmentTemplate duration="2" initialization="init.mp4" media="$RepresentationID$-$Number$.m4s"/>`, SchemeTemplate, true},
		{"segment list", "static", `<SegmentList timescale="1000" duration="2000" startNumber="3"><Initialization sourceURL="init.mp4"/><SegmentURL media="a.m4s"/><SegmentURL media="b.m4s" mediaRange="0-9"/></SegmentList>`, SchemeList, true},
		{"segment base", "static", `<SegmentBase timescale="90000" presentationTimeOffset="9000" indexRange="200-300"><Initialization range="0-199"/></SegmentBase>`, SchemeBase, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atPeriod := addressingDump(t, periodMPD(tc.typ, tc.addressing, ""))
			atAS := addressingDump(t, periodMPD(tc.typ, "", tc.addressing))
			if !strings.Contains(atAS, fmt.Sprintf("scheme=%d", tc.wantScheme)) || tc.wantSegments && !strings.Contains(atAS, "\n  {") {
				t.Fatalf("AdaptationSet-level reference addresses nothing:\n%s", atAS)
			}
			if atPeriod != atAS {
				pl, al := strings.Split(atPeriod, "\n"), strings.Split(atAS, "\n")
				for i := range min(len(pl), len(al)) {
					if pl[i] != al[i] {
						t.Fatalf("Period level differs from AdaptationSet level at line %d:\nPeriod:        %s\nAdaptationSet: %s", i, pl[i], al[i])
					}
				}
				t.Errorf("Period level lists %d lines, AdaptationSet level %d", len(pl), len(al))
			}
		})
	}
}

// A Representation's addressing takes each attribute from the lowest level
// that states it. Period: everything; AdaptationSet: only media; v0 only
// timescale.
func TestAddressingAttributesComeFromTheLowestLevel(t *testing.T) {
	raw := `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
 <Period id="p0" duration="PT4S">
  <SegmentTemplate timescale="1000" presentationTimeOffset="500" startNumber="5" duration="2000"
                   initialization="p-init.mp4" media="p-$Number$.m4s"/>
  <AdaptationSet mimeType="video/mp4">
   <SegmentTemplate media="as-$Number$.m4s"/>
   <Representation id="v0" bandwidth="1"><SegmentTemplate timescale="2000"/></Representation>
   <Representation id="v1" bandwidth="1"/>
  </AdaptationSet>
 </Period>
</MPD>`
	p := parseOrFail(t, raw)
	period, as := p.Periods[0], p.Periods[0].AdaptationSets[0]
	for _, tc := range []struct {
		rep    string
		timing Timing
		first  string
	}{
		{"v0", Timing{Timescale: 2000, PresentationTimeOffset: 500, StartNumber: 5, Duration: 2000}, "as-5.m4s"},
		{"v1", Timing{Timescale: 1000, PresentationTimeOffset: 500, StartNumber: 5, Duration: 2000}, "as-5.m4s"},
	} {
		t.Run(tc.rep, func(t *testing.T) {
			a := p.Addressing(addressingMPDURL, period, as, repByID(t, as, tc.rep))
			if a.Timing() != tc.timing {
				t.Errorf("Timing = %+v, want %+v", a.Timing(), tc.timing)
			}
			if init, _ := a.Init(); init.URL != "https://o.test/live/p-init.mp4" {
				t.Errorf("Init = %q, want the Period's", init.URL)
			}
			segs, _ := a.Segments(addressingNow)
			if len(segs) == 0 || segs[0].Media.URL != "https://o.test/live/"+tc.first {
				t.Errorf("Segments = %v, want to start at %s", segmentURLs(segs), tc.first)
			}
		})
	}
}

// A SegmentTimeline the AdaptationSet's template does not state is the
// Period's: a child element is inherited when absent, like an attribute.
func TestPeriodTimelineIsInheritedWhenAbsent(t *testing.T) {
	a := firstAddressing(t, addressingMPD("static", `mediaPresentationDuration="PT4S"`, `<SegmentTemplate timescale="1000" initialization="i.mp4" media="$Time$.m4s"><SegmentTimeline><S t="0" d="2000" r="1"/></SegmentTimeline></SegmentTemplate>
<AdaptationSet mimeType="video/mp4"><SegmentTemplate media="as-$Time$.m4s"/><Representation id="v0" bandwidth="1"/></AdaptationSet>`))
	segs, _ := a.Segments(addressingNow)
	want := []string{"https://o.test/live/as-0.m4s", "https://o.test/live/as-2000.m4s"}
	if got := segmentURLs(segs); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Segments = %v, want %v", got, want)
	}
}

// The default @timescale of 1 applies after every level has been consulted:
// a Period's 48000 reaches a Representation whose AdaptationSet template does
// not state one, and a Period that states none leaves the default.
func TestPeriodTimescaleIsInheritedBeforeTheDefault(t *testing.T) {
	for _, tc := range []struct {
		name, period, as string
		want             uint64
	}{
		{"Period states it, nothing lower", `<SegmentTemplate timescale="48000" duration="96000" initialization="i.mp4" media="$Number$.m4s"/>`, ``, 48000},
		{"Period states it, AdaptationSet template omits it", `<SegmentTemplate timescale="48000" duration="96000" initialization="i.mp4"/>`, `<SegmentTemplate media="$Number$.m4s"/>`, 48000},
		{"AdaptationSet states it over the Period's", `<SegmentTemplate timescale="48000" duration="96000" initialization="i.mp4" media="$Number$.m4s"/>`, `<SegmentTemplate timescale="1000" duration="2000"/>`, 1000},
		{"nobody states it", `<SegmentTemplate duration="2" initialization="i.mp4" media="$Number$.m4s"/>`, `<SegmentTemplate/>`, 1},
		{"Period list states it", `<SegmentList timescale="48000" duration="96000"/>`, `<SegmentList><SegmentURL media="a.m4s"/></SegmentList>`, 48000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := firstAddressing(t, addressingMPD("static", `mediaPresentationDuration="PT4S"`, tc.period+`<AdaptationSet mimeType="video/mp4">`+tc.as+`<Representation id="v0" bandwidth="1"/></AdaptationSet>`))
			if got := a.Timing().Timescale; got != tc.want {
				t.Errorf("Timescale = %d, want %d", got, tc.want)
			}
		})
	}
}

// Each Period's Representations use that Period's addressing.
func TestEachPeriodHasItsOwnPeriodLevelTemplate(t *testing.T) {
	raw := `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT8S">
 <Period id="p0" duration="PT4S">
  <SegmentTemplate timescale="1" duration="2" initialization="one/init.mp4" media="one/$RepresentationID$-$Number$.m4s"/>
  <AdaptationSet mimeType="video/mp4"><Representation id="v0" bandwidth="1"/></AdaptationSet>
 </Period>
 <Period id="p1" start="PT4S" duration="PT4S">
  <SegmentTemplate timescale="1" duration="4" initialization="two/init.mp4" media="two/$RepresentationID$-$Number$.m4s"/>
  <AdaptationSet mimeType="video/mp4"><Representation id="v0" bandwidth="1"/></AdaptationSet>
 </Period>
</MPD>`
	p := parseOrFail(t, raw)
	for i, want := range [][]string{
		{"https://o.test/live/one/v0-1.m4s", "https://o.test/live/one/v0-2.m4s"},
		{"https://o.test/live/two/v0-1.m4s"},
	} {
		period := p.Periods[i]
		as := period.AdaptationSets[0]
		segs, _ := p.Addressing(addressingMPDURL, period, as, as.Representations[0]).Segments(addressingNow)
		if got := segmentURLs(segs); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("period %s: Segments = %v, want %v", period.ID, got, want)
		}
	}
}

// $RepresentationID$ in a Period-level media or initialization is the
// Representation's own, per Representation.
func TestPeriodLevelTemplateExpandsPerRepresentation(t *testing.T) {
	p := parseOrFail(t, periodMPD("static", `<SegmentTemplate timescale="1" duration="2" initialization="$RepresentationID$/init.mp4" media="$RepresentationID$/$Number$.m4s"/>`, ""))
	var got []string
	for _, as := range p.Periods[0].AdaptationSets {
		for _, rep := range as.Representations {
			a := p.Addressing(addressingMPDURL, p.Periods[0], as, rep)
			init, _ := a.Init()
			segs, _ := a.Segments(time.Now())
			if len(segs) == 0 {
				t.Fatalf("%s lists no segments", rep.ID)
			}
			got = append(got, init.URL, segs[0].Media.URL)
		}
	}
	want := "https://o.test/live/v0/v0/init.mp4,https://o.test/live/v0/v0/1.m4s,https://o.test/live/v1/v1/init.mp4,https://o.test/live/v1/v1/1.m4s,https://o.test/live/a0/a0/init.mp4,https://o.test/live/a0/a0/1.m4s,https://o.test/live/a1/a1/init.mp4,https://o.test/live/a1/a1/1.m4s"
	if strings.Join(got, ",") != want {
		t.Errorf("got\n%v\nwant\n%s", got, want)
	}
}
