package mpd

import (
	"fmt"
	"path"
	"testing"
)

// firstValue is a concrete value of what a addresses: the file name of its
// first segment, or the range of its index.
func firstValue(a *Addressing) string {
	if a.Scheme() == SchemeBase {
		idx, _ := a.Index()
		return fmt.Sprintf("index %d-%d", idx.Range.Start, idx.Range.End)
	}
	segs, _ := a.Segments(addressingNow)
	if len(segs) == 0 {
		return "no segments"
	}
	return path.Base(segs[0].Media.URL)
}

// A level that states addressing of its own overrides the addressing of the
// levels above it, whatever the kind (ISO/IEC 23009-1): an AdaptationSet's
// SegmentList is not displaced by the Period's SegmentTemplate. A level that
// states none takes the Period's, and one of the same kind inherits its
// attributes.
func TestOwnAddressingOverridesAnotherKindFromPeriod(t *testing.T) {
	const (
		tmpl     = `<SegmentTemplate timescale="1000" duration="2000" initialization="i.mp4" media="t-$Number$.m4s"/>`
		tmplAttr = `<SegmentTemplate timescale="1000"/>`
		list     = `<SegmentList timescale="1000" duration="2000"><SegmentURL media="l.m4s"/></SegmentList>`
		base     = `<SegmentBase timescale="1000" indexRange="200-300"/>`
	)
	for _, tc := range []struct {
		name, period, as string
		scheme           Scheme
		value            string
	}{
		{"Period template, AdaptationSet list", tmpl, list, SchemeList, "l.m4s"},
		{"Period template, AdaptationSet base", tmpl, base, SchemeBase, "index 200-300"},
		{"Period list, AdaptationSet template", list, tmpl, SchemeTemplate, "t-1.m4s"},
		{"Period list, AdaptationSet base", list, base, SchemeBase, "index 200-300"},
		{"Period base, AdaptationSet template", base, tmpl, SchemeTemplate, "t-1.m4s"},
		{"Period base, AdaptationSet list", base, list, SchemeList, "l.m4s"},
		{"Period attribute-only template, AdaptationSet list", tmplAttr, list, SchemeList, "l.m4s"},
		{"Period attribute-only template, AdaptationSet base", tmplAttr, base, SchemeBase, "index 200-300"},
		{"Period template, AdaptationSet template", tmpl, `<SegmentTemplate media="as-$Number$.m4s"/>`, SchemeTemplate, "as-1.m4s"},
		{"Period template, AdaptationSet nothing", tmpl, ``, SchemeTemplate, "t-1.m4s"},
		{"Period list, AdaptationSet nothing", list, ``, SchemeList, "l.m4s"},
		{"Period base, AdaptationSet nothing", base, ``, SchemeBase, "index 200-300"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := firstAddressing(t, periodMPD("static", tc.period, tc.as))
			if got := firstValue(a); a.Scheme() != tc.scheme || got != tc.value {
				t.Errorf("scheme %d, %s; want scheme %d, %s", a.Scheme(), got, tc.scheme, tc.value)
			}
		})
	}
}

// The same holds one level down, for every pair of different kinds: a
// Representation's own element is not displaced by the Period's element of
// another kind, which its AdaptationSet, stating none, passes down; a
// sibling Representation that states none inherits the Period's.
func TestRepresentationOwnAddressingOverridesAnotherKindFromPeriod(t *testing.T) {
	type kind struct {
		xml    string
		scheme Scheme
		value  string
	}
	kinds := map[string]kind{
		"template": {`<SegmentTemplate timescale="1000" duration="2000" media="%s-$Number$.m4s"/>`, SchemeTemplate, "%s-1.m4s"},
		"list":     {`<SegmentList timescale="1000" duration="2000"><SegmentURL media="%s.m4s"/></SegmentList>`, SchemeList, "%s.m4s"},
		"base":     {`<SegmentBase timescale="1000" indexRange="%s"/>`, SchemeBase, "index %s"},
	}
	arg := map[string][2]string{"template": {"p", "own"}, "list": {"p", "own"}, "base": {"7-8", "3-4"}}
	for _, tc := range []struct{ period, rep string }{
		{"template", "list"}, {"template", "base"},
		{"list", "template"}, {"list", "base"},
		{"base", "template"}, {"base", "list"},
	} {
		t.Run("Period "+tc.period+", Representation "+tc.rep, func(t *testing.T) {
			pk, rk := kinds[tc.period], kinds[tc.rep]
			pArg, rArg := arg[tc.period][0], arg[tc.rep][1]
			raw := fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
 <Period id="p0" duration="PT4S">%s
  <AdaptationSet mimeType="video/mp4">
   <Representation id="v0" bandwidth="1"><BaseURL>v0/</BaseURL>%s</Representation>
   <Representation id="v1" bandwidth="1"><BaseURL>v1/</BaseURL></Representation>
  </AdaptationSet>
 </Period>
</MPD>`, fmt.Sprintf(pk.xml, pArg), fmt.Sprintf(rk.xml, rArg))
			p := parseOrFail(t, raw)
			period, as := p.Periods[0], p.Periods[0].AdaptationSets[0]
			for _, want := range []struct {
				id     string
				scheme Scheme
				value  string
			}{
				{"v0", rk.scheme, fmt.Sprintf(rk.value, rArg)},
				{"v1", pk.scheme, fmt.Sprintf(pk.value, pArg)},
			} {
				a := p.Addressing(addressingMPDURL, period, as, repByID(t, as, want.id))
				if got := firstValue(a); a.Scheme() != want.scheme || got != want.value {
					t.Errorf("%s: scheme %d, %s; want scheme %d, %s", want.id, a.Scheme(), got, want.scheme, want.value)
				}
			}
		})
	}
}

// A Representation that states addressing of its own does not inherit an
// element of another kind from its AdaptationSet, for each pair of different
// kinds: a sibling Representation that states none inherits the
// AdaptationSet's, and neither takes a timescale from an element of
// another kind.
func TestRepresentationOwnAddressingOverridesAnotherKindFromAdaptationSet(t *testing.T) {
	type kind struct {
		xml    string // with the argument of the level
		scheme Scheme
		value  string
	}
	// The AdaptationSet's element states timescale 48000; the Representation's
	// states none.
	asKinds := map[string]kind{
		"template": {`<SegmentTemplate timescale="48000" duration="96000" media="%s-$Number$.m4s"/>`, SchemeTemplate, "%s-1.m4s"},
		"list":     {`<SegmentList timescale="48000" duration="96000"><SegmentURL media="%s.m4s"/></SegmentList>`, SchemeList, "%s.m4s"},
		"base":     {`<SegmentBase timescale="48000" indexRange="%s"/>`, SchemeBase, "index %s"},
	}
	repKinds := map[string]kind{
		"template": {`<SegmentTemplate duration="2" media="%s-$Number$.m4s"/>`, SchemeTemplate, "%s-1.m4s"},
		"list":     {`<SegmentList duration="2"><SegmentURL media="%s.m4s"/></SegmentList>`, SchemeList, "%s.m4s"},
		"base":     {`<SegmentBase indexRange="%s"/>`, SchemeBase, "index %s"},
	}
	asArg := map[string]string{"template": "as", "list": "as", "base": "7-8"}
	repArg := map[string]string{"template": "own", "list": "own", "base": "3-4"}
	for _, tc := range []struct{ as, rep string }{
		{"template", "list"}, {"template", "base"},
		{"list", "template"}, {"list", "base"},
		{"base", "template"}, {"base", "list"},
	} {
		t.Run("AdaptationSet "+tc.as+", Representation "+tc.rep, func(t *testing.T) {
			ak, rk := asKinds[tc.as], repKinds[tc.rep]
			raw := fmt.Sprintf(`<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
 <Period id="p0" duration="PT4S">
  <AdaptationSet mimeType="video/mp4">%s
   <Representation id="v0" bandwidth="1"><BaseURL>v0/</BaseURL>%s</Representation>
   <Representation id="v1" bandwidth="1"><BaseURL>v1/</BaseURL></Representation>
  </AdaptationSet>
 </Period>
</MPD>`, fmt.Sprintf(ak.xml, asArg[tc.as]), fmt.Sprintf(rk.xml, repArg[tc.rep]))
			p := parseOrFail(t, raw)
			period, as := p.Periods[0], p.Periods[0].AdaptationSets[0]
			for _, want := range []struct {
				id        string
				scheme    Scheme
				value     string
				timescale uint64
			}{
				{"v0", rk.scheme, fmt.Sprintf(rk.value, repArg[tc.rep]), 1},
				{"v1", ak.scheme, fmt.Sprintf(ak.value, asArg[tc.as]), 48000},
			} {
				a := p.Addressing(addressingMPDURL, period, as, repByID(t, as, want.id))
				if got := firstValue(a); a.Scheme() != want.scheme || got != want.value || a.Timing().Timescale != want.timescale {
					t.Errorf("%s: scheme %d, %s, timescale %d; want scheme %d, %s, timescale %d", want.id, a.Scheme(), got, a.Timing().Timescale, want.scheme, want.value, want.timescale)
				}
			}
		})
	}
}

// With a Period element too: a Representation's own element of the kind the
// Period states does not take the Period's attributes past an
// AdaptationSet that states another kind. Each level inherits from the
// level directly above it, as before.
func TestRepresentationTemplateUnderAdaptationSetListTakesNothingFromPeriod(t *testing.T) {
	raw := `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
 <Period id="p0" duration="PT4S">
  <SegmentTemplate timescale="48000" duration="96000" media="p-$Number$.m4s"/>
  <AdaptationSet mimeType="video/mp4"><SegmentList timescale="1000" duration="2000"><SegmentURL media="l.m4s"/></SegmentList>
   <Representation id="v0" bandwidth="1"><SegmentTemplate duration="2" media="own-$Number$.m4s"/></Representation>
   <Representation id="v1" bandwidth="1"/>
  </AdaptationSet>
 </Period>
</MPD>`
	p := parseOrFail(t, raw)
	period, as := p.Periods[0], p.Periods[0].AdaptationSets[0]
	for _, want := range []struct {
		id        string
		scheme    Scheme
		value     string
		timescale uint64
	}{{"v0", SchemeTemplate, "own-1.m4s", 1}, {"v1", SchemeList, "l.m4s", 1000}} {
		a := p.Addressing(addressingMPDURL, period, as, repByID(t, as, want.id))
		if got := firstValue(a); a.Scheme() != want.scheme || got != want.value || a.Timing().Timescale != want.timescale {
			t.Errorf("%s: scheme %d, %s, timescale %d; want scheme %d, %s, timescale %d", want.id, a.Scheme(), got, a.Timing().Timescale, want.scheme, want.value, want.timescale)
		}
	}
}

// A Period-level element that cannot be decoded is ignored, and it costs the
// levels below no addressing. At an AdaptationSet or a Representation a
// malformed attribute loses every SegmentList and SegmentBase of the MPD:
// that is old behaviour and is kept (the Period level is read apart from it).
func TestMalformedPeriodLevelElementIsIgnored(t *testing.T) {
	const (
		list = `<SegmentList timescale="1000" duration="2000"><SegmentURL media="l.m4s"/></SegmentList>`
		base = `<SegmentBase timescale="1000" indexRange="200-300"/>`
	)
	for _, attr := range []string{`timescale="abc"`, `duration="2.5"`, `startNumber="-1"`} {
		for _, period := range []string{
			fmt.Sprintf(`<SegmentTemplate %s media="m.m4s"/>`, attr),
			fmt.Sprintf(`<SegmentList %s><SegmentURL media="p.m4s"/></SegmentList>`, attr),
			fmt.Sprintf(`<SegmentBase %s indexRange="1-2"/>`, attr),
		} {
			for _, below := range []struct {
				as     string
				scheme Scheme
				n      int
			}{{list, SchemeList, 1}, {base, SchemeBase, 0}} {
				t.Run(period+" over "+below.as, func(t *testing.T) {
					a := firstAddressing(t, periodMPD("static", period, below.as))
					segs, _ := a.Segments(addressingNow)
					if a.Scheme() != below.scheme || len(segs) != below.n {
						t.Errorf("scheme %d with %d segments, want scheme %d with %d", a.Scheme(), len(segs), below.scheme, below.n)
					}
				})
			}
		}
	}
}

// An element that cannot be decoded at an AdaptationSet or a Representation
// loses every SegmentList of the MPD, the readable ones too; a SegmentBase is
// lost for a malformed @timescale only (its other attributes are not read).
func TestMalformedLowerLevelElementKeepsItsOldEffect(t *testing.T) {
	for _, tc := range []struct {
		element string
		scheme  Scheme
	}{
		{`<SegmentList timescale="abc" duration="2"><SegmentURL media="a.m4s"/></SegmentList>`, SchemeNone},
		{`<SegmentList duration="2.5"><SegmentURL media="a.m4s"/></SegmentList>`, SchemeNone},
		{`<SegmentList startNumber="-1"><SegmentURL media="a.m4s"/></SegmentList>`, SchemeNone},
		{`<SegmentBase timescale="abc" indexRange="1-2"/>`, SchemeNone},
		{`<SegmentBase duration="2.5" indexRange="1-2"/>`, SchemeBase},
		{`<SegmentBase startNumber="-1" indexRange="1-2"/>`, SchemeBase},
	} {
		for _, level := range []string{"AdaptationSet", "Representation"} {
			t.Run(level+" "+tc.element, func(t *testing.T) {
				as, rep := tc.element, ""
				if level == "Representation" {
					as, rep = "", tc.element
				}
				raw := addressingMPD("static", `mediaPresentationDuration="PT4S"`,
					`<AdaptationSet mimeType="video/mp4">`+as+`<Representation id="v0" bandwidth="1"><BaseURL>v/</BaseURL>`+rep+`</Representation>
<Representation id="v1" bandwidth="1"><BaseURL>w/</BaseURL><SegmentList duration="2"><SegmentURL media="g.m4s"/></SegmentList></Representation></AdaptationSet>`)
				p := parseOrFail(t, raw)
				as0 := p.Periods[0].AdaptationSets[0]
				for _, r := range as0.Representations {
					want := tc.scheme
					if want == SchemeBase && r.ID == "v1" {
						want = SchemeList
					}
					if got := p.Addressing(addressingMPDURL, p.Periods[0], as0, r).Scheme(); got != want {
						t.Errorf("%s: scheme %d, want %d", r.ID, got, want)
					}
				}
			})
		}
	}
}

// A lower level's own value wins over the Period's, for a SegmentList and a
// SegmentBase as for a template: its timescale, and an explicit
// presentationTimeOffset of 0 over a non-zero one.
func TestLowerLevelValueWinsOverPeriodForListAndBase(t *testing.T) {
	for _, tc := range []struct {
		name, period, as string
		want             Timing
	}{
		{"list timescale",
			`<SegmentList timescale="48000" presentationTimeOffset="900" duration="96000"/>`,
			`<SegmentList timescale="1000" duration="2000"><SegmentURL media="a.m4s"/></SegmentList>`,
			Timing{Timescale: 1000, PresentationTimeOffset: 900, StartNumber: 1, Duration: 2000}},
		{"list explicit zero offset",
			`<SegmentList timescale="48000" presentationTimeOffset="900" duration="96000"/>`,
			`<SegmentList presentationTimeOffset="0" duration="2000"><SegmentURL media="a.m4s"/></SegmentList>`,
			Timing{Timescale: 48000, PresentationTimeOffset: 0, StartNumber: 1, Duration: 2000}},
		{"base timescale",
			`<SegmentBase timescale="48000" presentationTimeOffset="900"/>`,
			`<SegmentBase timescale="1000" indexRange="1-2"/>`,
			Timing{Timescale: 1000, PresentationTimeOffset: 900, StartNumber: 1}},
		{"base explicit zero offset",
			`<SegmentBase timescale="48000" presentationTimeOffset="900"/>`,
			`<SegmentBase presentationTimeOffset="0" indexRange="1-2"/>`,
			Timing{Timescale: 48000, PresentationTimeOffset: 0, StartNumber: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstAddressing(t, periodMPD("static", tc.period, tc.as)).Timing(); got != tc.want {
				t.Errorf("Timing = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// What a Period states stays in that Period: a later Period with no
// addressing of its own, anywhere, has none.
func TestPeriodLevelAddressingDoesNotLeakToTheNextPeriod(t *testing.T) {
	const (
		tmpl = `<SegmentTemplate timescale="1" duration="2" initialization="i.mp4" media="$Number$.m4s"/>`
		list = `<SegmentList timescale="1" duration="2"><SegmentURL media="a.m4s"/></SegmentList>`
		base = `<SegmentBase timescale="1" indexRange="1-2"/>`
	)
	for _, tc := range []struct {
		name, addressing string
		scheme           Scheme
	}{{"template", tmpl, SchemeTemplate}, {"list", list, SchemeList}, {"base", base, SchemeBase}} {
		t.Run(tc.name, func(t *testing.T) {
			period := func(id, start, level string) string {
				return fmt.Sprintf(`<Period id="%s" start="%s" duration="PT4S">%s<AdaptationSet mimeType="video/mp4"><Representation id="v0" bandwidth="1"><BaseURL>v.mp4</BaseURL></Representation></AdaptationSet></Period>`, id, start, level)
			}
			raw := `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT12S">` +
				period("p0", "PT0S", tc.addressing) + period("p1", "PT4S", "") + period("p2", "PT8S", tc.addressing) + `</MPD>`
			p := parseOrFail(t, raw)
			for i, want := range []Scheme{tc.scheme, SchemeNone, tc.scheme} {
				period := p.Periods[i]
				as := period.AdaptationSets[0]
				a := p.Addressing(addressingMPDURL, period, as, as.Representations[0])
				segs, _ := a.Segments(addressingNow)
				if a.Scheme() != want || (want == SchemeNone && len(segs) != 0) {
					t.Errorf("period %s: scheme %d with %d segments, want scheme %d", period.ID, a.Scheme(), len(segs), want)
				}
			}
		})
	}
}
