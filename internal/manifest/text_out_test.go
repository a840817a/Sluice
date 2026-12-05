package manifest

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// A DASH channel's subtitles are served alongside its video and audio: a
// text AdaptationSet, and one whose media type the parser cannot tell (stpp
// in application/mp4 without a contentType), each get a timeline of the
// segments the A/V barrier index published for them.
func TestTextAdaptationSetsAreServedWithTheirSegments(t *testing.T) {
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v0" codecs="avc1.64001e" bandwidth="790142" width="640" height="360">
        <SegmentTemplate timescale="1000" duration="2000" initialization="v/init.mp4" media="v/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="a0" codecs="mp4a.40.2" bandwidth="128000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="a/init.mp4" media="a/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="application/mp4" contentType="text" lang="en">
      <Representation id="t0" codecs="wvtt" bandwidth="1000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="t/init.mp4" media="t/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="application/mp4" lang="de">
      <Representation id="s0" codecs="stpp" bandwidth="1000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="s/init.mp4" media="s/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	var segs []indextest.Seg
	for _, as := range p.Periods[0].AdaptationSets {
		ref := index.RepRef{PeriodID: "p0", ASID: as.ID, RepID: as.Representations[0].ID, MediaType: string(as.MediaType)}
		for no := uint64(1); no <= 3; no++ {
			segs = append(segs, indextest.Segs(ref, index.SegmentState{
				SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
			})...)
		}
	}
	indextest.Publish(t, ci, segs...)

	xml := generateOrFail(t, raw, ci.Snapshot())
	for _, id := range []string{"t0", "s0"} {
		re := regexp.MustCompile(`(?s)<Representation id="` + id + `".*?<S t="0" d="2000" r="2"/>.*?</Representation>`)
		if !re.MatchString(xml) {
			t.Errorf("Representation %s is not served with its three segments:\n%s", id, xml)
		}
	}
}

// A served AdaptationSet names its media type with contentType, and keeps the
// source's Role elements, so a player that does not read mimeType + codecs
// still finds the subtitles. The parser infers text from stpp, so a source set
// without a contentType is served with one.
func TestAdaptationSetsCarryContentTypeAndRole(t *testing.T) {
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v0" codecs="avc1.64001e" bandwidth="790142" width="640" height="360">
        <SegmentTemplate timescale="1000" duration="2000" initialization="v/init.mp4" media="v/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Representation id="a0" codecs="mp4a.40.2" bandwidth="128000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="a/init.mp4" media="a/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="application/mp4" contentType="text" lang="en">
      <Role schemeIdUri="urn:mpeg:dash:role:2011" value="subtitle"/>
      <Representation id="t0" codecs="wvtt" bandwidth="1000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="t/init.mp4" media="t/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="application/mp4" lang="de">
      <Representation id="s0" codecs="stpp" bandwidth="1000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="s/init.mp4" media="s/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	var segs []indextest.Seg
	for _, as := range p.Periods[0].AdaptationSets {
		ref := index.RepRef{PeriodID: "p0", ASID: as.ID, RepID: as.Representations[0].ID, MediaType: string(as.MediaType)}
		for no := uint64(1); no <= 3; no++ {
			segs = append(segs, indextest.Segs(ref, index.SegmentState{
				SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
			})...)
		}
	}
	indextest.Publish(t, ci, segs...)

	xml := generateOrFail(t, raw, ci.Snapshot())
	for _, want := range []string{
		`(?s)<AdaptationSet[^>]*mimeType="video/mp4"[^>]*contentType="video"`,
		`(?s)<AdaptationSet[^>]*mimeType="audio/mp4"[^>]*contentType="audio"`,
		`(?s)<AdaptationSet[^>]*lang="de"[^>]*contentType="text"|<AdaptationSet[^>]*contentType="text"[^>]*lang="de"`,
		`(?s)<AdaptationSet[^>]*contentType="text"[^>]*>\s*<Role schemeIdUri="urn:mpeg:dash:role:2011" value="subtitle"\s*/>\s*<Representation id="t0"`,
	} {
		if !regexp.MustCompile(want).MatchString(xml) {
			t.Errorf("served MPD does not match %s:\n%s", want, xml)
		}
	}
}

// A served AdaptationSet keeps the source's Accessibility elements (audio
// description, CEA-608 caption signalling), ahead of its Role elements as the
// DASH schema orders them, and the served MPD parses back to the same set.
func TestAdaptationSetsCarryAccessibility(t *testing.T) {
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Accessibility schemeIdUri="urn:scte:dash:cc:cea-608:2015" value="CC1=eng;CC3=spa"/>
      <Representation id="v0" codecs="avc1.64001e" bandwidth="790142" width="640" height="360">
        <SegmentTemplate timescale="1000" duration="2000" initialization="v/init.mp4" media="v/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en">
      <Accessibility id="ad" schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"/>
      <Role schemeIdUri="urn:mpeg:dash:role:2011" value="description"/>
      <Representation id="a0" codecs="mp4a.40.2" bandwidth="128000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="a/init.mp4" media="a/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="application/mp4" contentType="text" lang="en">
      <Role schemeIdUri="urn:mpeg:dash:role:2011" value="subtitle"/>
      <Representation id="t0" codecs="wvtt" bandwidth="1000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="t/init.mp4" media="t/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	var segs []indextest.Seg
	for _, as := range p.Periods[0].AdaptationSets {
		ref := index.RepRef{PeriodID: "p0", ASID: as.ID, RepID: as.Representations[0].ID, MediaType: string(as.MediaType)}
		for no := uint64(1); no <= 3; no++ {
			segs = append(segs, indextest.Segs(ref, index.SegmentState{
				SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
			})...)
		}
	}
	indextest.Publish(t, ci, segs...)

	xml := generateOrFail(t, raw, ci.Snapshot())
	for _, want := range []string{
		`(?s)<AdaptationSet[^>]*contentType="video"[^>]*>\s*<Accessibility schemeIdUri="urn:scte:dash:cc:cea-608:2015" value="CC1=eng;CC3=spa"\s*/>\s*<Representation id="v0"`,
		`(?s)<AdaptationSet[^>]*contentType="audio"[^>]*>\s*<Accessibility id="ad" schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"\s*/>\s*<Role schemeIdUri="urn:mpeg:dash:role:2011" value="description"\s*/>\s*<Representation id="a0"`,
		`(?s)<AdaptationSet[^>]*contentType="text"[^>]*>\s*<Role schemeIdUri="urn:mpeg:dash:role:2011" value="subtitle"\s*/>\s*<Representation id="t0"`,
	} {
		if !regexp.MustCompile(want).MatchString(xml) {
			t.Errorf("served MPD does not match %s:\n%s", want, xml)
		}
	}

	back, err := imdp.Parse([]byte(xml))
	if err != nil {
		t.Fatalf("served MPD does not parse: %v\n%s", err, xml)
	}
	got := back.Periods[0].AdaptationSets
	if len(got) != 3 {
		t.Fatalf("served MPD has %d AdaptationSets, want 3", len(got))
	}
	want := []imdp.Accessibility{{SchemeIDURI: "urn:scte:dash:cc:cea-608:2015", Value: "CC1=eng;CC3=spa"}}
	if !reflect.DeepEqual(got[0].Accessibility, want) {
		t.Errorf("video Accessibility after round trip = %+v, want %+v", got[0].Accessibility, want)
	}
	want = []imdp.Accessibility{{ID: "ad", SchemeIDURI: "urn:tva:metadata:cs:AudioPurposeCS:2007", Value: "1"}}
	if !reflect.DeepEqual(got[1].Accessibility, want) {
		t.Errorf("audio Accessibility after round trip = %+v, want %+v", got[1].Accessibility, want)
	}
	if len(got[2].Accessibility) != 0 {
		t.Errorf("text Accessibility after round trip = %+v, want none", got[2].Accessibility)
	}
}

// A source Role that spells a slot scheme cannot guess the per-manifest
// nonce, so it is written as the Role it is, and a later AdaptationSet's
// Accessibility stays on that AdaptationSet.
func TestSourceRoleCannotImpersonateAccessibilityPlaceholder(t *testing.T) {
	raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Role schemeIdUri="urn:sluice:slot:0000000000000000:0"/>
      <Representation id="v0" codecs="avc1.64001e" bandwidth="790142" width="640" height="360">
        <SegmentTemplate timescale="1000" duration="2000" initialization="v/init.mp4" media="v/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio">
      <Accessibility schemeIdUri="urn:later" value="later"/>
      <Representation id="a0" codecs="mp4a.40.2" bandwidth="128000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="a/init.mp4" media="a/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	var segs []indextest.Seg
	for _, as := range p.Periods[0].AdaptationSets {
		ref := index.RepRef{PeriodID: "p0", ASID: as.ID, RepID: as.Representations[0].ID, MediaType: string(as.MediaType)}
		for no := uint64(1); no <= 3; no++ {
			segs = append(segs, indextest.Segs(ref, index.SegmentState{
				SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
			})...)
		}
	}
	indextest.Publish(t, ci, segs...)

	xml := generateOrFail(t, raw, ci.Snapshot())
	if !strings.Contains(xml, `<Role schemeIdUri="urn:sluice:slot:0000000000000000:0"`) {
		t.Errorf("source Role was not written as a Role:\n%s", xml)
	}
	re := regexp.MustCompile(`(?s)<AdaptationSet[^>]*contentType="audio"[^>]*>\s*<Accessibility schemeIdUri="urn:later" value="later"\s*/>\s*<Representation id="a0"`)
	if !re.MatchString(xml) {
		t.Errorf("audio AdaptationSet lost its Accessibility:\n%s", xml)
	}
}
