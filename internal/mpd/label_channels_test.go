package mpd

import (
	"reflect"
	"strings"
	"testing"
)

const labelMPDHead = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
  <Period id="p0">`

const labelMPDTail = `
  </Period>
</MPD>`

const labelRepTail = `<SegmentTemplate timescale="1000" duration="2000" media="$Number$.m4s"/>`

func parseSets(t *testing.T, body string) []*ParsedAdaptationSet {
	t.Helper()
	p, err := Parse([]byte(labelMPDHead + body + labelMPDTail))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return p.Periods[0].AdaptationSets
}

// An AdaptationSet keeps every Label, in the origin's order, with its id and
// lang when it has them, and the text exactly as written: entities decoded,
// CDATA kept, non-ASCII untouched.
func TestAdaptationSetLabelsAreParsed(t *testing.T) {
	sets := parseSets(t, `
    <AdaptationSet mimeType="audio/mp4" lang="ja">
      <Label id="1" lang="en">Japanese &amp; &lt;more&gt; "quoted"</Label>
      <Label lang="ja">日本語（解説）</Label>
      <Label><![CDATA[a < b]]></Label>
      <Representation id="a0" bandwidth="1">`+labelRepTail+`</Representation>
    </AdaptationSet>`)
	want := []Label{
		{ID: "1", Lang: "en", Text: `Japanese & <more> "quoted"`},
		{Lang: "ja", Text: "日本語（解説）"},
		{Text: "a < b"},
	}
	if got := sets[0].Labels; !reflect.DeepEqual(got, want) {
		t.Errorf("Labels = %+v, want %+v", got, want)
	}
}

// A Label with no text says nothing and is dropped; one with only a space is
// kept as the origin wrote it only when it has text.
func TestEmptyLabelIsDropped(t *testing.T) {
	sets := parseSets(t, `
    <AdaptationSet mimeType="audio/mp4">
      <Label/>
      <Label id="x">  </Label>
      <Label> Main </Label>
      <Representation id="a0" bandwidth="1">`+labelRepTail+`</Representation>
    </AdaptationSet>`)
	want := []Label{{Text: " Main "}}
	if got := sets[0].Labels; !reflect.DeepEqual(got, want) {
		t.Errorf("Labels = %+v, want %+v", got, want)
	}
}

// Hundreds of Labels and a Label of several kilobytes are kept whole: the
// model holds no more than the origin MPD does.
func TestLargeLabelsAreKept(t *testing.T) {
	big := strings.Repeat("x", 8192)
	var b strings.Builder
	b.WriteString(`<AdaptationSet mimeType="audio/mp4"><Label>` + big + `</Label>`)
	for i := 0; i < 500; i++ {
		b.WriteString(`<Label>l</Label>`)
	}
	b.WriteString(`<Representation id="a0" bandwidth="1">` + labelRepTail + `</Representation></AdaptationSet>`)
	sets := parseSets(t, b.String())
	if got := sets[0].Labels; len(got) != 501 || got[0].Text != big {
		t.Errorf("got %d Labels, first of %d bytes; want 501, first of %d", len(got), len(got[0].Text), len(big))
	}
}

// AudioChannelConfiguration is read at both levels, several to a level, in
// order. A set's own are the set's; a Representation's stay on it.
func TestChannelConfigurationsAreParsedAtBothLevels(t *testing.T) {
	sets := parseSets(t, `
    <AdaptationSet mimeType="audio/mp4">
      <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="6"/>
      <AudioChannelConfiguration id="m" schemeIdUri="tag:dolby.com,2014:dash:audio_channel_configuration:2011" value="F801"/>
      <Representation id="a0" bandwidth="1">
        <AudioChannelConfiguration schemeIdUri="urn:mpeg:mpegB:cicp:ChannelConfiguration" value="2"/>
        `+labelRepTail+`
      </Representation>
      <Representation id="a1" bandwidth="1">`+labelRepTail+`</Representation>
    </AdaptationSet>`)
	as := sets[0]
	wantAS := []ChannelConfiguration{
		{SchemeIDURI: "urn:mpeg:dash:23003:3:audio_channel_configuration:2011", Value: "6"},
		{ID: "m", SchemeIDURI: "tag:dolby.com,2014:dash:audio_channel_configuration:2011", Value: "F801"},
	}
	if !reflect.DeepEqual(as.ChannelConfigurations, wantAS) {
		t.Errorf("set ChannelConfigurations = %+v, want %+v", as.ChannelConfigurations, wantAS)
	}
	wantRep := []ChannelConfiguration{{SchemeIDURI: "urn:mpeg:mpegB:cicp:ChannelConfiguration", Value: "2"}}
	if got := as.Representations[0].ChannelConfigurations; !reflect.DeepEqual(got, wantRep) {
		t.Errorf("a0 ChannelConfigurations = %+v, want %+v", got, wantRep)
	}
	if got := as.Representations[1].ChannelConfigurations; len(got) != 0 {
		t.Errorf("a1 ChannelConfigurations = %+v, want none", got)
	}
}

// A configuration with no value is kept (the schema makes value optional); one
// with no schemeIdUri says nothing a player can read and is dropped.
func TestMalformedChannelConfigurations(t *testing.T) {
	sets := parseSets(t, `
    <AdaptationSet mimeType="audio/mp4">
      <AudioChannelConfiguration schemeIdUri="urn:x"/>
      <AudioChannelConfiguration value="2"/>
      <AudioChannelConfiguration/>
      <Representation id="a0" bandwidth="1">
        <AudioChannelConfiguration value="2"/>
        `+labelRepTail+`
      </Representation>
    </AdaptationSet>`)
	want := []ChannelConfiguration{{SchemeIDURI: "urn:x"}}
	if got := sets[0].ChannelConfigurations; !reflect.DeepEqual(got, want) {
		t.Errorf("ChannelConfigurations = %+v, want %+v", got, want)
	}
	if got := sets[0].Representations[0].ChannelConfigurations; len(got) != 0 {
		t.Errorf("Representation ChannelConfigurations = %+v, want none", got)
	}
}

// Labels and configurations belong to the AdaptationSet they sit in, found by
// position: the second set's are not the first's.
func TestLabelsAndConfigurationsStayWithTheirSet(t *testing.T) {
	sets := parseSets(t, `
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v0" bandwidth="1">`+labelRepTail+`</Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4">
      <Label>Second</Label>
      <AudioChannelConfiguration schemeIdUri="urn:x" value="1"/>
      <Representation id="a0" bandwidth="1">`+labelRepTail+`</Representation>
    </AdaptationSet>`)
	if len(sets[0].Labels) != 0 || len(sets[0].ChannelConfigurations) != 0 {
		t.Errorf("first set has %+v %+v, want nothing", sets[0].Labels, sets[0].ChannelConfigurations)
	}
	if len(sets[1].Labels) != 1 || len(sets[1].ChannelConfigurations) != 1 {
		t.Errorf("second set has %+v %+v, want one each", sets[1].Labels, sets[1].ChannelConfigurations)
	}
}
