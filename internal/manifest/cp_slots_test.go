package manifest

import (
	"bytes"
	"encoding/xml"
	"reflect"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// twoASSourceMPD is a source with two AdaptationSets, representation "v0" in
// the first and "v1" in the second. as0 and as1 are spliced into each
// AdaptationSet; rep0 and rep1 into each Representation.
func twoASSourceMPD(as0, rep0, as1, rep1 string) string {
	return `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:cenc="urn:mpeg:cenc:2013" type="static" mediaPresentationDuration="PT8S"
     profiles="urn:mpeg:dash:profile:isoff-main:2011">
  <Period id="1" duration="PT8S">
    <AdaptationSet mimeType="video/mp4">
      ` + as0 + `
      <SegmentTemplate timescale="90000" duration="180180" startNumber="1"
                       initialization="init.mp4" media="$Number%09d$.m4s"/>
      <Representation id="v0" width="1920" height="1080" bandwidth="6000000" codecs="avc1.4d4028">` + rep0 + `</Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="video/mp4">
      ` + as1 + `
      <SegmentTemplate timescale="90000" duration="180180" startNumber="1"
                       initialization="init.mp4" media="$Number%09d$.m4s"/>
      <Representation id="v1" width="1280" height="720" bandwidth="3000000" codecs="avc1.4d4028">` + rep1 + `</Representation>
    </AdaptationSet>
  </Period>
</MPD>`
}

// twoASIndex publishes one segment for each of twoASSourceMPD's
// representations, so both AdaptationSets are served.
func twoASIndex(t *testing.T) index.Snapshot {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	for _, ref := range []index.RepRef{
		{PeriodID: "1", ASID: "0", RepID: "v0", MediaType: index.MediaVideo},
		{PeriodID: "1", ASID: "1", RepID: "v1", MediaType: index.MediaVideo},
	} {
		indextest.Publish(t, ci, indextest.Segs(ref, index.SegmentState{
			SegNo: 1, StartPTS: 0, EndPTS: 180180, Timescale: 90000,
			Path: "/x/" + ref.ASID + ".m4s", InitPath: "/x/" + ref.ASID + "-init.mp4",
		})...)
	}
	return ci.Snapshot()
}

// cpPlacement maps where each ContentProtection sits in doc ("as0",
// "as1/v1", ...) to the text of the <foo> markers inside it, in document
// order. A ContentProtection with no marker contributes "".
func cpPlacement(t *testing.T, doc []byte) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	dec := xml.NewDecoder(bytes.NewReader(doc))
	asIdx := -1
	var where string
	var inCP, inFoo bool
	var markers []string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch tk := tok.(type) {
		case xml.StartElement:
			switch tk.Name.Local {
			case "AdaptationSet":
				asIdx++
				where = "as" + string(rune('0'+asIdx))
			case "Representation":
				for _, a := range tk.Attr {
					if a.Name.Local == "id" {
						where = "as" + string(rune('0'+asIdx)) + "/" + a.Value
					}
				}
			case "ContentProtection":
				inCP, markers = true, nil
			case "foo":
				inFoo = true
			}
		case xml.CharData:
			if inFoo {
				markers = append(markers, string(tk))
			}
		case xml.EndElement:
			switch tk.Name.Local {
			case "Representation":
				where = "as" + string(rune('0'+asIdx))
			case "foo":
				inFoo = false
			case "ContentProtection":
				if inCP {
					if len(markers) == 0 {
						markers = []string{""}
					}
					out[where] = append(out[where], markers...)
				}
				inCP = false
			}
		}
	}
	return out
}

func generateTwoAS(t *testing.T, src string, edit func(*imdp.ParsedMPD)) []byte {
	t.Helper()
	p, err := imdp.Parse([]byte(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if edit != nil {
		edit(p)
	}
	served, err := Generate(p, twoASIndex(t), cpTestConfig)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.Contains(string(served), cpSlotScheme) {
		t.Errorf("served manifest leaks a ContentProtection slot:\n%s", served)
	}
	return served
}

// Each ContentProtection lands where the source had it, carrying its own
// payload and no other: a payload on the wrong AdaptationSet hands the player
// another track's PSSH, and it asks the licence server for the wrong keys.
func TestServedContentProtectionStaysWithItsOwner(t *testing.T) {
	cases := []struct {
		name                 string
		as0, rep0, as1, rep1 string
		want                 map[string][]string
	}{
		{
			name: "same scheme, own payloads",
			as0:  `<ContentProtection schemeIdUri="urn:x" value="v"><foo>AS0</foo></ContentProtection>`,
			as1:  `<ContentProtection schemeIdUri="urn:x" value="v"><foo>AS1</foo></ContentProtection>`,
			want: map[string][]string{"as0": {"AS0"}, "as1": {"AS1"}},
		},
		{
			// go-mpd writes value="" where the source had it; a stub that
			// leaves an empty value out never matched, and the second
			// AdaptationSet's slot took the first one's payload.
			name: "empty value",
			as0:  `<ContentProtection schemeIdUri="urn:x" value=""><foo>AS0</foo></ContentProtection>`,
			as1:  `<ContentProtection schemeIdUri="urn:x"><foo>AS1</foo></ContentProtection>`,
			want: map[string][]string{"as0": {"AS0"}, "as1": {"AS1"}},
		},
		{
			// A Representation's ContentProtection stays on that
			// Representation; it must not take an AdaptationSet's slot.
			name: "representation level",
			rep0: `<ContentProtection schemeIdUri="urn:x"><foo>REP0</foo></ContentProtection>`,
			as1:  `<ContentProtection schemeIdUri="urn:x"><foo>AS1</foo></ContentProtection>`,
			want: map[string][]string{"as0/v0": {"REP0"}, "as1": {"AS1"}},
		},
		{
			name: "both levels in both AdaptationSets",
			as0:  `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>AS0</foo></ContentProtection>`,
			rep0: `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>REP0</foo></ContentProtection>`,
			as1:  `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>AS1</foo></ContentProtection>`,
			rep1: `<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>REP1</foo></ContentProtection>`,
			want: map[string][]string{"as0": {"AS0"}, "as0/v0": {"REP0"}, "as1": {"AS1"}, "as1/v1": {"REP1"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			served := generateTwoAS(t, twoASSourceMPD(tc.as0, tc.rep0, tc.as1, tc.rep1), nil)
			if got := cpPlacement(t, served); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ContentProtection placement = %v, want %v:\n%s", got, tc.want, served)
			}
		})
	}
}

// An AdaptationSet served decrypted carries no ContentProtection at either
// level, and the one still encrypted keeps its own.
func TestDecryptedAdaptationSetLendsNoContentProtection(t *testing.T) {
	src := twoASSourceMPD(
		`<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>AS0</foo></ContentProtection>`,
		`<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>REP0</foo></ContentProtection>`,
		`<ContentProtection schemeIdUri="urn:x" value="cenc"><foo>AS1</foo></ContentProtection>`,
		"")
	served := generateTwoAS(t, src, func(p *imdp.ParsedMPD) {
		// What dashdecrypt.Serve does to an AdaptationSet it stores clear.
		as := *p.Periods[0].AdaptationSets[0]
		as.ContentProtections, as.RawCPs, as.ParsedContentProtections = nil, nil, nil
		as.Representations = nil
		for _, r := range p.Periods[0].AdaptationSets[0].Representations {
			rep := *r
			rep.RawCPs, rep.ParsedContentProtections = nil, nil
			as.Representations = append(as.Representations, &rep)
		}
		p.Periods[0].AdaptationSets[0] = &as
	})
	want := map[string][]string{"as1": {"AS1"}}
	if got := cpPlacement(t, served); !reflect.DeepEqual(got, want) {
		t.Errorf("ContentProtection placement = %v, want %v:\n%s", got, want, served)
	}
}

// Both manifests keep a Representation's ContentProtection on that
// Representation, with its prefixed children.
func TestManifestsKeepRepresentationContentProtection(t *testing.T) {
	src := strings.Replace(cpSourceMPD(`xmlns:cenc="urn:mpeg:cenc:2013"`, ""),
		`codecs="avc1.4d4028"/>`,
		`codecs="avc1.4d4028"><ContentProtection schemeIdUri="urn:x"><cenc:pssh>REP</cenc:pssh><foo>REP</foo></ContentProtection></Representation>`, 1)
	served, local := generateBoth(t, src, cpTestConfig)
	for name, doc := range map[string][]byte{"served": served, "local": local} {
		want := map[string][]string{"as0/1": {"REP"}}
		if got := cpPlacement(t, doc); !reflect.DeepEqual(got, want) {
			t.Errorf("%s ContentProtection placement = %v, want %v:\n%s", name, got, want, doc)
		}
		if !strings.Contains(string(doc), `<cenc:pssh>REP</cenc:pssh>`) {
			t.Errorf("%s manifest lost the cenc:pssh:\n%s", name, doc)
		}
	}
}
