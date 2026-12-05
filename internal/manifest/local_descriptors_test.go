package manifest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

const descriptorsSrcMPD = `<?xml version="1.0"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" xmlns:cenc="urn:mpeg:cenc:2013" xmlns:mspr="urn:microsoft:playready"
     type="static" mediaPresentationDuration="PT8S" profiles="urn:mpeg:dash:profile:isoff-main:2011">
  <Period id="1" duration="PT8S">
    <AdaptationSet mimeType="application/mp4" contentType="text" lang="en">
      <Role schemeIdUri="urn:mpeg:dash:role:2011" value="subtitle"/>
      <Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="2"/>
      <SegmentTemplate timescale="90000" duration="180180" startNumber="1"
                       initialization="init.mp4" media="$Number%09d$.m4s"/>
      <Representation id="t0" bandwidth="1000" codecs="stpp"/>
    </AdaptationSet>
    <AdaptationSet mimeType="video/mp4">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc" cenc:default_KID="11111111-2222-3333-4444-555555555555"/>
      <ContentProtection schemeIdUri="urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95" value="MSPR 2.0">
        <mspr:pro>PLAYREADY-ORIGIN</mspr:pro>
      </ContentProtection>
      <ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed" value="Widevine">
        <cenc:pssh>WIDEVINE-PSSH</cenc:pssh>
      </ContentProtection>
      <SegmentTemplate timescale="90000" duration="180180" startNumber="1"
                       initialization="init.mp4" media="$Number%09d$.m4s"/>
      <Representation id="v0" width="1920" height="1080" bandwidth="6000000" codecs="avc1.4d4028"/>
    </AdaptationSet>
  </Period>
</MPD>`

// local.mpd carries the same source descriptors as the served manifest —
// contentType, Role, Accessibility, and the ContentProtection the DRM
// switches leave — and leaves the PlayReady LA_URL as the origin wrote it.
func TestLocalMPDCarriesTheServedDescriptors(t *testing.T) {
	channelDir := t.TempDir()
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	for _, ref := range []index.RepRef{
		{PeriodID: "1", ASID: "0", RepID: "t0", MediaType: index.MediaText},
		{PeriodID: "1", ASID: "1", RepID: "v0", MediaType: index.MediaVideo},
	} {
		indextest.Publish(t, ci, indextest.Segs(ref, index.SegmentState{
			SegNo: 1, StartPTS: 0, EndPTS: 180180, Timescale: 90000,
			Path:     filepath.Join(channelDir, ref.RepID, "1.m4s"),
			InitPath: filepath.Join(channelDir, ref.RepID, "init.mp4"),
		})...)
	}
	p, err := imdp.Parse([]byte(descriptorsSrcMPD))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	local, err := GenerateLocalMPD(p, ci.Snapshot(), channelDir, LocalDRM{PlayReady: false, Widevine: true})
	if err != nil {
		t.Fatalf("GenerateLocalMPD: %v", err)
	}
	doc := string(local)

	asets := strings.Split(doc, "<AdaptationSet")
	if len(asets) != 3 {
		t.Fatalf("got %d AdaptationSets, want 2:\n%s", len(asets)-1, doc)
	}
	textAS, videoAS := asets[1], asets[2]
	for _, want := range []string{
		`contentType="text"`,
		`<Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="2"/>`,
		`<Role schemeIdUri="urn:mpeg:dash:role:2011" value="subtitle"/>`,
	} {
		if !strings.Contains(textAS, want) {
			t.Errorf("text AdaptationSet lacks %s:\n%s", want, textAS)
		}
	}
	if strings.Index(textAS, "<Accessibility") > strings.Index(textAS, "<Role") {
		t.Errorf("Accessibility must precede Role in the schema order:\n%s", textAS)
	}
	for _, want := range []string{
		`schemeIdUri="urn:mpeg:dash:mp4protection:2011"`,
		`cenc:default_KID="11111111-2222-3333-4444-555555555555"`,
		`schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"`,
		`<cenc:pssh>WIDEVINE-PSSH</cenc:pssh>`,
	} {
		if !strings.Contains(videoAS, want) {
			t.Errorf("video AdaptationSet lacks %s:\n%s", want, videoAS)
		}
	}
	// PlayReady is switched off, so its element is gone, as in the served
	// manifest.
	if strings.Contains(doc, "9a04f079") || strings.Contains(doc, "PLAYREADY-ORIGIN") {
		t.Errorf("local.mpd carries the disabled PlayReady ContentProtection:\n%s", doc)
	}

	// With PlayReady on, its element is written as the origin spelled it.
	local, err = GenerateLocalMPD(p, ci.Snapshot(), channelDir, LocalDRM{PlayReady: true, Widevine: true})
	if err != nil {
		t.Fatalf("GenerateLocalMPD: %v", err)
	}
	if !strings.Contains(string(local), `<mspr:pro>PLAYREADY-ORIGIN</mspr:pro>`) {
		t.Errorf("local.mpd rewrote or lost the PlayReady element:\n%s", local)
	}
}
