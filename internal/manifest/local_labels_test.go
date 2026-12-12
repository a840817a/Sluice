package manifest

import (
	"encoding/xml"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// publishUnder publishes three segments of every Representation of p that
// names a SegmentTemplate and whose id is not in skip, as files under dir,
// the way the store names them.
func publishUnder(t *testing.T, p *imdp.ParsedMPD, dir string, skip ...string) index.Snapshot {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{})
	var segs []indextest.Seg
	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			for _, rep := range as.Representations {
				if (rep.SegTemplate == nil && as.SegTemplate == nil) || contains(skip, rep.ID) {
					continue
				}
				ref := index.RepRef{PeriodID: period.ID, ASID: as.ID, RepID: rep.ID, MediaType: string(as.MediaType)}
				repDir := filepath.Join(dir, "periods", period.ID, rep.ID)
				for no := uint64(1); no <= 3; no++ {
					segs = append(segs, indextest.Segs(ref, index.SegmentState{
						SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
						Path:     filepath.Join(repDir, fmt.Sprintf("%d.m4s", no)),
						InitPath: filepath.Join(repDir, "init.mp4"),
					})...)
				}
			}
		}
	}
	indextest.Publish(t, ci, segs...)
	return ci.Snapshot()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// manifestsOf renders raw as the served manifest and as local.mpd over one
// snapshot that holds every Representation of raw but those in skip.
func manifestsOf(t *testing.T, raw string, skip ...string) (served, local string) {
	t.Helper()
	p, err := imdp.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	dir := t.TempDir()
	snap := publishUnder(t, p, dir, skip...)
	served = generateOrFail(t, raw, snap)
	out, err := GenerateLocalMPD(p, snap, dir, LocalDRM{PlayReady: true, Widevine: true})
	if err != nil {
		t.Fatalf("GenerateLocalMPD: %v", err)
	}
	return served, string(out)
}

type stDesc struct {
	ID     string `xml:"id,attr"`
	Scheme string `xml:"schemeIdUri,attr"`
	Value  string `xml:"value,attr"`
}

type stLabel struct {
	ID   string `xml:"id,attr"`
	Lang string `xml:"lang,attr"`
	Text string `xml:",chardata"`
}

type stRep struct {
	ID  string   `xml:"id,attr"`
	CCs []stDesc `xml:"AudioChannelConfiguration"`
}

type stSet struct {
	CCs    []stDesc  `xml:"AudioChannelConfiguration"`
	Labels []stLabel `xml:"Label"`
	Reps   []stRep   `xml:"Representation"`
}

type stPeriod struct {
	ID   string  `xml:"id,attr"`
	Sets []stSet `xml:"AdaptationSet"`
}

type stMPD struct {
	Periods []stPeriod `xml:"Period"`
}

// statements reads the Label and AudioChannelConfiguration elements of a
// manifest, one string each in document order; the string names the Period,
// the AdaptationSet (by the id of its first Representation) and, for a
// Representation's configuration, the Representation.
func statements(t *testing.T, doc string) []string {
	t.Helper()
	var m stMPD
	if err := xml.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatalf("manifest is not XML: %v\n%s", err, doc)
	}
	var out []string
	for _, p := range m.Periods {
		for _, s := range p.Sets {
			where := p.ID + "/" + s.Reps[0].ID
			for _, c := range s.CCs {
				out = append(out, fmt.Sprintf("%s set cc %+v", where, c))
			}
			for _, l := range s.Labels {
				out = append(out, fmt.Sprintf("%s set label %+v", where, l))
			}
			for _, r := range s.Reps {
				for _, c := range r.CCs {
					out = append(out, fmt.Sprintf("%s rep %s cc %+v", where, r.ID, c))
				}
			}
		}
	}
	return out
}

// childNames returns the names of the child elements of the first element
// named parent in doc whose block holds marker, in document order, leaving
// out what is nested in a Representation or a SegmentList.
func childNames(t *testing.T, doc, parent, marker string) []string {
	t.Helper()
	for _, block := range strings.Split(doc, "<"+parent)[1:] {
		if !strings.Contains(block[:strings.Index(block, "</"+parent+">")], marker) {
			continue
		}
		dec := xml.NewDecoder(strings.NewReader("<" + parent + block[:strings.Index(block, "</"+parent+">")+len("</"+parent+">")]))
		var names []string
		depth := 0
		for {
			tok, err := dec.Token()
			if err != nil {
				break
			}
			switch tok := tok.(type) {
			case xml.StartElement:
				if depth == 1 {
					names = append(names, tok.Name.Local)
				}
				depth++
			case xml.EndElement:
				depth--
			}
		}
		return names
	}
	t.Fatalf("no %s holds %q:\n%s", parent, marker, doc)
	return nil
}

func TestLocalMPDCarriesTheOriginsLabelsAndChannelConfigurations(t *testing.T) {
	_, local := manifestsOf(t, labelOrigin)
	cc6 := `{ID: Scheme:urn:mpeg:dash:23003:3:audio_channel_configuration:2011 Value:6}`
	want := []string{
		`p0/a0 set cc ` + cc6,
		`p0/a0 set cc {ID:dd Scheme:tag:dolby.com,2014:dash:audio_channel_configuration:2011 Value:F801}`,
		`p0/a0 set label {ID:l1 Lang:en Text:Fish & Chips <"live">}`,
		`p0/a0 set label {ID: Lang:ja Text:「日本語（解説）」}`,
		`p0/a0 set label {ID: Lang: Text:plain}`,
		`p0/a1 rep a1 cc {ID: Scheme:urn:mpeg:dash:23003:3:audio_channel_configuration:2011 Value:1}`,
		`p0/a1 rep a2 cc {ID: Scheme:urn:mpeg:dash:23003:3:audio_channel_configuration:2011 Value:2}`,
		`p0/t0 set label {ID: Lang: Text:English}`,
	}
	if got := statements(t, local); !reflect.DeepEqual(got, want) {
		t.Errorf("local.mpd states\n%s\nwant\n%s\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), local)
	}
}

// Label and descriptor attributes with an ampersand, a quote and an angle
// bracket in them are written escaped.
func TestLocalMPDEscapesLabelAttributes(t *testing.T) {
	raw := strings.Replace(labelOrigin, `<Label id="l1" lang="en">`, `<Label id="a&amp;b&quot;c" lang="x&lt;y">`, 1)
	_, local := manifestsOf(t, raw)
	if !strings.Contains(local, `<Label id="a&amp;b&#34;c" lang="x&lt;y">`) {
		t.Errorf("Label attributes are not escaped:\n%s", local)
	}
	if got := statements(t, local); !strings.Contains(strings.Join(got, "\n"), `{ID:a&b"c Lang:x<y Text:Fish & Chips <"live">}`) {
		t.Errorf("Label does not read back as the origin wrote it:\n%s", strings.Join(got, "\n"))
	}
}

// local.mpd states what the served manifest states of the same sources, set by
// set: the same Labels, the same configurations at the same level, and the
// same decision for a Period.
func TestLocalMPDStatesWhatTheServedManifestStates(t *testing.T) {
	withDolby := strings.Replace(labelOrigin, `<Label>English</Label>`, `<Label id="x" lang="en">English &amp; more</Label>`, 1)
	for _, tc := range []struct {
		name string
		raw  string
		any  bool
	}{
		{"labels and both levels", labelOrigin, true},
		{"a label with special characters", withDolby, true},
		{"configured at the set", originOf(period("p0", otherSet("video", "v0", ""), audioSet("ja", cc("1"), "a0"), audioSet("en", cc("2"), "a1"))), true},
		{"configured on the Representations", originOf(period("p0", audioSet("ja", "", "a0:1"), audioSet("en", "", "a1:2", "a2:3"))), true},
		{"one audio Representation without", originOf(period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1"))), true},
		{"two Periods, one complete", originOf(
			period("p0", audioSet("ja", cc("1"), "a0")),
			period("p1", audioSet("ja", cc("1"), "b0"), audioSet("en", "", "b1"))), true},
		{"no audio", originOf(period("p0", otherSet("video", "v0", ""), otherSet("text", "t0", ""))), true},
		{"neither", originOf(period("p0", `<AdaptationSet mimeType="video/mp4" contentType="video"><Representation id="v0" codecs="avc1.64001e" bandwidth="1000">`+tmpl("v0")+`</Representation></AdaptationSet>`)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served, local := manifestsOf(t, tc.raw)
			want, got := statements(t, served), statements(t, local)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("local.mpd states\n%s\nthe served manifest states\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if tc.any && len(want) == 0 {
				t.Errorf("the case states nothing, so it compares nothing:\n%s", served)
			}
			if !tc.any && (len(want) > 0 || strings.Contains(local, "<Label") || strings.Contains(local, "AudioChannelConfiguration")) {
				t.Errorf("a source with neither element gains one:\n%s", local)
			}
		})
	}
}

// The decision is made over the audio Representations local.mpd writes: one the
// served manifest announces from its SegmentTemplate before any segment is
// stored is not in local.mpd, so it cannot take the Period's configurations
// away from it.
func TestLocalMPDJudgesTheRepresentationsItWrites(t *testing.T) {
	raw := originOf(period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1")))
	served, local := manifestsOf(t, raw, "a1")
	if got := statements(t, served); len(got) != 2 || strings.Contains(strings.Join(got, ""), " cc ") {
		t.Errorf("the served manifest, which lists a1, states\n%s", strings.Join(got, "\n"))
	}
	got := statements(t, local)
	if len(got) != 2 || !strings.Contains(got[0], "set cc") || !strings.Contains(got[0], "Value:1") {
		t.Errorf("local.mpd, which does not list a1, states\n%s", strings.Join(got, "\n"))
	}
	if strings.Contains(local, `id="a1"`) {
		t.Errorf("local.mpd lists a1:\n%s", local)
	}

	// A Period whose audio local.mpd leaves out entirely states none.
	_, local = manifestsOf(t, originOf(period("p0", otherSet("video", "v0", ""), audioSet("ja", cc("1"), "a0"))), "a0")
	if strings.Contains(local, "AudioChannelConfiguration") {
		t.Errorf("a Period with no audio writes a configuration:\n%s", local)
	}
}

// In an AdaptationSet the configurations stand first, then the Labels, then
// the ContentProtection, Accessibility and Role local.mpd always wrote, then the
// Representations; in a Representation the configuration stands ahead of its
// ContentProtection and its SegmentList.
func TestLocalMPDElementOrder(t *testing.T) {
	cp := `<ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>`
	raw := strings.Replace(labelOrigin, `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>`,
		cp+`<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="2"/>`, 1)
	raw = strings.Replace(raw, `<Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"/>`,
		`<Accessibility schemeIdUri="urn:tva:metadata:cs:AudioPurposeCS:2007" value="1"/>`+cp, 1)
	_, local := manifestsOf(t, raw)

	got := childNames(t, local, "AdaptationSet", `id="a0"`)
	want := []string{"AudioChannelConfiguration", "AudioChannelConfiguration", "Label", "Label", "Label", "ContentProtection", "Accessibility", "Role", "Representation"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("set a0 holds %v, want %v", got, want)
	}
	got = childNames(t, local, "Representation", `id="a2"`)
	want = []string{"AudioChannelConfiguration", "ContentProtection", "SegmentList"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Representation a2 holds %v, want %v", got, want)
	}
}
