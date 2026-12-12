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

const (
	acc51 = `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="6"/>`
	accEC = `<AudioChannelConfiguration id="dd" schemeIdUri="tag:dolby.com,2014:dash:audio_channel_configuration:2011" value="F801"/>`
)

// labelOrigin has a set of every kind: video with no Label, an audio set with
// three Labels, a Role, an Accessibility and two configurations at the set,
// an audio set whose Representations state a configuration each, and a text
// set. Every audio Representation has a configuration, which the manifest
// serves only then (channels_all_test.go).
const labelOrigin = `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">
  <Period id="p0">
    <AdaptationSet mimeType="video/mp4" contentType="video">
      <Representation id="v0" codecs="avc1.64001e" bandwidth="790142" width="640" height="360">
        <SegmentTemplate timescale="1000" duration="2000" initialization="v/init.mp4" media="v/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio" lang="ja">
      <Role schemeIdUri="urn:mpeg:dash:role:2011" value="commentary"/>
      <Label id="l1" lang="en">Fish &amp; Chips &lt;"live"&gt;</Label>
      <Label lang="ja">「日本語（解説）」</Label>
      <Label>plain</Label>
      <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="6"/>
      <AudioChannelConfiguration id="dd" schemeIdUri="tag:dolby.com,2014:dash:audio_channel_configuration:2011" value="F801"/>
      <Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"/>
      <Representation id="a0" codecs="mp4a.40.2" bandwidth="128000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="a/init.mp4" media="a/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en">
      <Representation id="a1" codecs="mp4a.40.2" bandwidth="64000">
        <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="1"/>
        <SegmentTemplate timescale="1000" duration="2000" initialization="b/init.mp4" media="b/$Number$.m4s" startNumber="1"/>
      </Representation>
      <Representation id="a2" codecs="mp4a.40.2" bandwidth="128000">
        <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>
        <SegmentTemplate timescale="1000" duration="2000" initialization="c/init.mp4" media="c/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
    <AdaptationSet mimeType="application/mp4" contentType="text" lang="en">
      <Role schemeIdUri="urn:mpeg:dash:role:2011" value="subtitle"/>
      <Label>English</Label>
      <Representation id="t0" codecs="wvtt" bandwidth="1000">
        <SegmentTemplate timescale="1000" duration="2000" initialization="t/init.mp4" media="t/$Number$.m4s" startNumber="1"/>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

// publishAll publishes three segments of every Representation of the first
// period of p whose id is in reps.
func publishAll(t *testing.T, p *imdp.ParsedMPD, reps ...string) index.Snapshot {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	var segs []indextest.Seg
	for _, as := range p.Periods[0].AdaptationSets {
		for _, rep := range as.Representations {
			listed := false
			for _, id := range reps {
				listed = listed || id == rep.ID
			}
			if !listed {
				continue
			}
			ref := index.RepRef{PeriodID: "p0", ASID: as.ID, RepID: rep.ID, MediaType: string(as.MediaType)}
			for no := uint64(1); no <= 3; no++ {
				segs = append(segs, indextest.Segs(ref, index.SegmentState{
					SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
				})...)
			}
		}
	}
	indextest.Publish(t, ci, segs...)
	return ci.Snapshot()
}

func serveOrigin(t *testing.T, raw string, reps ...string) string {
	t.Helper()
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return generateOrFail(t, raw, publishAll(t, p, reps...))
}

// asBlock returns the served AdaptationSet whose first Representation is
// repID, from its opening tag to its closing one.
func asBlock(t *testing.T, xml, repID string) string {
	t.Helper()
	for _, block := range regexp.MustCompile(`(?s)<AdaptationSet.*?</AdaptationSet>`).FindAllString(xml, -1) {
		if strings.Contains(block, `<Representation id="`+repID+`"`) {
			return block
		}
	}
	t.Fatalf("no served AdaptationSet holds Representation %s:\n%s", repID, xml)
	return ""
}

// Each served AdaptationSet carries its source Labels, with id and lang, in
// the origin's order, and the configurations of the set and of each
// Representation stay where the origin put them. What the served manifest
// says parses back to what the origin said.
func TestLabelsAndChannelConfigurationsAreServed(t *testing.T) {
	xml := serveOrigin(t, labelOrigin, "v0", "a0", "a1", "a2", "t0")

	ja := asBlock(t, xml, "a0")
	for _, want := range []string{
		`<Label id="l1" lang="en">Fish &amp; Chips &lt;&#34;live&#34;&gt;</Label>`,
		`<Label lang="ja">「日本語（解説）」</Label>`,
		`<Label>plain</Label>`,
		acc51, accEC,
	} {
		if !strings.Contains(ja, want) {
			t.Errorf("served audio set lacks %s:\n%s", want, ja)
		}
	}
	if strings.Index(ja, "Fish") > strings.Index(ja, "日本語") || strings.Index(ja, "日本語") > strings.Index(ja, ">plain<") {
		t.Errorf("Labels are not in the origin's order:\n%s", ja)
	}
	if strings.Index(ja, "audio_channel_configuration:2011\" value=\"6\"") > strings.Index(ja, `id="dd"`) {
		t.Errorf("configurations are not in the origin's order:\n%s", ja)
	}

	back, err := imdp.Parse([]byte(xml))
	if err != nil {
		t.Fatalf("served MPD does not parse: %v\n%s", err, xml)
	}
	sets := back.Periods[0].AdaptationSets
	wantLabels := []imdp.Label{
		{ID: "l1", Lang: "en", Text: `Fish & Chips <"live">`},
		{Lang: "ja", Text: "「日本語（解説）」"},
		{Text: "plain"},
	}
	if !reflect.DeepEqual(sets[1].Labels, wantLabels) {
		t.Errorf("audio Labels after round trip = %+v, want %+v", sets[1].Labels, wantLabels)
	}
	if got := sets[3].Labels; !reflect.DeepEqual(got, []imdp.Label{{Text: "English"}}) {
		t.Errorf("text Labels after round trip = %+v", got)
	}
	if len(sets[0].Labels) != 0 || len(sets[0].ChannelConfigurations) != 0 {
		t.Errorf("video set gained %+v %+v", sets[0].Labels, sets[0].ChannelConfigurations)
	}
	wantCC := []imdp.ChannelConfiguration{
		{SchemeIDURI: "urn:mpeg:dash:23003:3:audio_channel_configuration:2011", Value: "6"},
		{ID: "dd", SchemeIDURI: "tag:dolby.com,2014:dash:audio_channel_configuration:2011", Value: "F801"},
	}
	if !reflect.DeepEqual(sets[1].ChannelConfigurations, wantCC) {
		t.Errorf("audio set configurations after round trip = %+v, want %+v", sets[1].ChannelConfigurations, wantCC)
	}
	// The second set's configurations are its Representations': a1 and a2
	// each state their own, and the set has none.
	if len(sets[2].ChannelConfigurations) != 0 {
		t.Errorf("a set gained the configuration of its Representations: %+v", sets[2].ChannelConfigurations)
	}
	for i, value := range []string{"1", "2"} {
		want := []imdp.ChannelConfiguration{{SchemeIDURI: "urn:mpeg:dash:23003:3:audio_channel_configuration:2011", Value: value}}
		if got := sets[2].Representations[i].ChannelConfigurations; !reflect.DeepEqual(got, want) {
			t.Errorf("Representation %d configurations after round trip = %+v, want %+v", i, got, want)
		}
	}
}

// The elements stand in the order the DASH schema gives a set's children:
// AudioChannelConfiguration and Label (RepresentationBase) before
// Accessibility and Role, and those before the Representations; in a
// Representation the configuration comes ahead of the SegmentTemplate.
func TestLabelsAndChannelConfigurationsAreInSchemaOrder(t *testing.T) {
	xml := serveOrigin(t, labelOrigin, "v0", "a0", "a1", "a2", "t0")
	set := asBlock(t, xml, "a0")
	order := []string{"<AudioChannelConfiguration", "<Label", "<Accessibility", "<Role", "<Representation"}
	last := -1
	for _, el := range order {
		i := strings.Index(set, el)
		if i < 0 {
			t.Fatalf("served set has no %s:\n%s", el, set)
		}
		if i < last {
			t.Errorf("%s stands before an element the schema puts ahead of it:\n%s", el, set)
		}
		last = i
	}
	if i, j := strings.LastIndex(set, "<AudioChannelConfiguration"), strings.Index(set, "<Label"); i > j {
		t.Errorf("a configuration stands after a Label:\n%s", set)
	}
	rep := asBlock(t, xml, "a2")
	rep = rep[strings.Index(rep, `<Representation id="a2"`):]
	if i := strings.Index(rep, "<AudioChannelConfiguration"); i < 0 || i > strings.Index(rep, "<SegmentTemplate") {
		t.Errorf("Representation a2: the configuration is not inside it, ahead of its SegmentTemplate:\n%s", rep)
	}
}

// A Representation the manifest leaves out takes its configuration with it,
// and the one left in neither gains it nor loses its own: the served
// Representations say what the origin said about each.
func TestDroppedRepresentationTakesItsConfigurationWithIt(t *testing.T) {
	raw := strings.Replace(labelOrigin, `<Representation id="a1" codecs="mp4a.40.2" bandwidth="64000">
        <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="1"/>
        <SegmentTemplate timescale="1000" duration="2000" initialization="b/init.mp4" media="b/$Number$.m4s" startNumber="1"/>
      </Representation>`, `<Representation id="a1" codecs="mp4a.40.2" bandwidth="64000">
        <AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="9"/>
        <SegmentBase indexRange="0-1"/>
      </Representation>`, 1)
	if raw == labelOrigin {
		t.Fatal("test origin was not changed")
	}
	// a1 names no SegmentTemplate and has no published segments: it is
	// left out. a2 stays.
	xml := serveOrigin(t, raw, "v0", "a0", "a2", "t0")
	set := asBlock(t, xml, "a2")
	if strings.Contains(set, `id="a1"`) || strings.Contains(set, `value="9"`) {
		t.Errorf("the dropped Representation's configuration is still served:\n%s", set)
	}
	if got := strings.Count(set, "<AudioChannelConfiguration"); got != 1 || !strings.Contains(set, `value="2"`) {
		t.Errorf("a2 should keep exactly its own configuration:\n%s", set)
	}
}

// A configuration a Representation states is not lifted to its set, where it
// would speak for the Representations beside it, and a sibling's is not
// copied to it.
func TestRepresentationConfigurationIsNotHoistedToItsSet(t *testing.T) {
	xml := serveOrigin(t, labelOrigin, "v0", "a0", "a1", "a2", "t0")
	set := asBlock(t, xml, "a1")
	head := set[:strings.Index(set, "<Representation")]
	if strings.Contains(head, "AudioChannelConfiguration") {
		t.Errorf("the set carries a configuration only a2 states:\n%s", set)
	}
	a1 := set[strings.Index(set, `<Representation id="a1"`):strings.Index(set, `<Representation id="a2"`)]
	if strings.Count(a1, "AudioChannelConfiguration") != 1 || !strings.Contains(a1, `value="1"`) {
		t.Errorf("a1 does not carry exactly its own configuration:\n%s", a1)
	}
}

// A source with neither element is served as it was: taking the elements out
// of a served manifest that has them leaves the manifest of the same source
// without them.
func TestSourceWithoutLabelsServesAsBefore(t *testing.T) {
	bare := regexp.MustCompile(`(?m)^\s*<(Label|AudioChannelConfiguration)\b.*$\n`).ReplaceAllString(labelOrigin, "")
	if strings.Contains(bare, "<Label") || strings.Contains(bare, "AudioChannelConfiguration") {
		t.Fatal("test origin still has the elements")
	}
	reps := []string{"v0", "a0", "a1", "a2", "t0"}
	without := serveOrigin(t, bare, reps...)
	with := serveOrigin(t, labelOrigin, reps...)
	if strings.Contains(without, "<Label") || strings.Contains(without, "AudioChannelConfiguration") {
		t.Errorf("a source with neither element is served with one:\n%s", without)
	}
	stripped := regexp.MustCompile(`(?m)^\s*<(Label|AudioChannelConfiguration)\b.*$\n`).ReplaceAllString(with, "")
	if stripped != without {
		t.Errorf("the elements are not the only difference:\n%s\nwant\n%s", stripped, without)
	}
}

// In a Representation, and in a set, the configuration stands ahead of the
// ContentProtection of the same level, and a protected source's
// ContentProtection is served as it was.
func TestChannelConfigurationStandsAheadOfContentProtection(t *testing.T) {
	cp := `<ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>`
	raw := strings.Replace(labelOrigin, `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>`,
		cp+`<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>`, 1)
	raw = strings.Replace(raw, `<Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"/>`,
		`<Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"/>`+cp, 1)
	xml := serveOrigin(t, raw, "v0", "a0", "a1", "a2", "t0")

	rep := asBlock(t, xml, "a2")
	rep = rep[strings.Index(rep, `<Representation id="a2"`):]
	acc, prot := strings.Index(rep, "<AudioChannelConfiguration"), strings.Index(rep, "<ContentProtection")
	if acc < 0 || prot < 0 || acc > prot || prot > strings.Index(rep, "<SegmentTemplate") {
		t.Errorf("Representation a2 is not configuration, ContentProtection, SegmentTemplate:\n%s", rep)
	}
	set := asBlock(t, xml, "a0")
	if strings.Count(set, "<ContentProtection") != 1 || strings.Index(set, "<AudioChannelConfiguration") > strings.Index(set, "<ContentProtection") {
		t.Errorf("set a0: the configurations are not ahead of its ContentProtection:\n%s", set)
	}
}

// A Label's id and lang are written escaped, so an attribute with a quote, an
// ampersand or an angle bracket in it reads back as the origin wrote it.
func TestLabelAttributesAreEscaped(t *testing.T) {
	raw := strings.Replace(labelOrigin, `<Label id="l1" lang="en">`, `<Label id="a&amp;b&quot;c" lang="x&lt;y">`, 1)
	xml := serveOrigin(t, raw, "v0", "a0", "a1", "a2", "t0")
	back, err := imdp.Parse([]byte(xml))
	if err != nil {
		t.Fatalf("served MPD does not parse: %v\n%s", err, xml)
	}
	want := imdp.Label{ID: `a&b"c`, Lang: "x<y", Text: `Fish & Chips <"live">`}
	if got := back.Periods[0].AdaptationSets[1].Labels[0]; got != want {
		t.Errorf("Label after round trip = %+v, want %+v", got, want)
	}
}

// The attributes of the descriptors a served set writes itself, an
// AudioChannelConfiguration at the set and at a Representation, and the
// Accessibility and Role beside them, are escaped: each reads back as the
// origin wrote it.
func TestDescriptorAttributesAreEscaped(t *testing.T) {
	const (
		id     = `a&b"c<d`
		scheme = `urn:x?a=1&b="2"<3`
		value  = `v&"<`
	)
	attrs := `id="a&amp;b&quot;c&lt;d" schemeIdUri="urn:x?a=1&amp;b=&quot;2&quot;&lt;3" value="v&amp;&quot;&lt;"`
	raw := strings.Replace(labelOrigin, `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="6"/>`,
		`<AudioChannelConfiguration `+attrs+`/>`, 1)
	raw = strings.Replace(raw, `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>`,
		`<AudioChannelConfiguration `+attrs+`/>`, 1)
	raw = strings.Replace(raw, `<Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"/>`,
		`<Accessibility `+attrs+`/>`, 1)
	raw = strings.Replace(raw, `<Role schemeIdUri="urn:mpeg:dash:role:2011" value="commentary"/>`,
		`<Role schemeIdUri="urn:x?a=1&amp;b=&quot;2&quot;&lt;3" value="v&amp;&quot;&lt;"/>`, 1)
	xml := serveOrigin(t, raw, "v0", "a0", "a1", "a2", "t0")
	back, err := imdp.Parse([]byte(xml))
	if err != nil {
		t.Fatalf("served MPD does not parse: %v\n%s", err, xml)
	}
	want := imdp.ChannelConfiguration{ID: id, SchemeIDURI: scheme, Value: value}
	sets := back.Periods[0].AdaptationSets
	if got := sets[1].ChannelConfigurations[0]; got != want {
		t.Errorf("set configuration after round trip = %+v, want %+v", got, want)
	}
	if got := sets[2].Representations[1].ChannelConfigurations[0]; got != want {
		t.Errorf("Representation configuration after round trip = %+v, want %+v", got, want)
	}
	if got := sets[1].Accessibility[0]; got != (imdp.Accessibility{ID: id, SchemeIDURI: scheme, Value: value}) {
		t.Errorf("Accessibility after round trip = %+v", got)
	}
	if r := sets[1].Roles[0]; r.SchemeIDURI == nil || *r.SchemeIDURI != scheme || r.Value == nil || *r.Value != value {
		t.Errorf("Role after round trip = %+v", r)
	}
}
