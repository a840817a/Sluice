package manifest

import (
	"regexp"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// cc spells an AudioChannelConfiguration whose value tells it from the others
// in a test origin.
func cc(value string) string {
	return `<AudioChannelConfiguration schemeIdUri="urn:mpeg:dash:23003:3:audio_channel_configuration:2011" value="` + value + `"/>`
}

// tmpl is the SegmentTemplate of the Representation named id.
func tmpl(id string) string {
	return `<SegmentTemplate timescale="1000" duration="2000" initialization="` + id + `/init.mp4" media="` + id + `/$Number$.m4s" startNumber="1"/>`
}

// audioSet is an audio AdaptationSet whose Label is "L-" and its lang, with
// setCC at the set and the Representations of reps: each "id" or "id:cc",
// where cc is the value of the configuration it states.
func audioSet(lang, setCC string, reps ...string) string {
	var b strings.Builder
	b.WriteString(`<AdaptationSet mimeType="audio/mp4" contentType="audio" lang="` + lang + `"><Label>L-` + lang + `</Label>` + setCC)
	for _, r := range reps {
		id, value, _ := strings.Cut(r, ":")
		b.WriteString(`<Representation id="` + id + `" codecs="mp4a.40.2" bandwidth="64000">`)
		if value != "" {
			b.WriteString(cc(value))
		}
		b.WriteString(tmpl(id) + `</Representation>`)
	}
	return b.String() + `</AdaptationSet>`
}

// otherSet is a video or text AdaptationSet, with extra as its first child.
func otherSet(kind, id, extra string) string {
	mime, codecs := "video/mp4", "avc1.64001e"
	if kind == "text" {
		mime, codecs = "application/mp4", "wvtt"
	}
	return `<AdaptationSet mimeType="` + mime + `" contentType="` + kind + `"><Label>L-` + id + `</Label>` + extra +
		`<Representation id="` + id + `" codecs="` + codecs + `" bandwidth="1000">` + tmpl(id) + `</Representation></AdaptationSet>`
}

// unservedRep is a Representation the generator leaves out: it has no
// SegmentTemplate and no published segment, so nothing names its segments.
func unservedRep(id, extra string) string {
	return `<Representation id="` + id + `" codecs="mp4a.40.2" bandwidth="64000">` + extra + `<SegmentBase indexRange="0-1"/></Representation>`
}

// period is a Period named id of the given AdaptationSets.
func period(id string, sets ...string) string {
	return `<Period id="` + id + `">` + strings.Join(sets, "") + `</Period>`
}

func originOf(periods ...string) string {
	return `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT6S" minBufferTime="PT2S" profiles="urn:mpeg:dash:profile:isoff-live:2011">` +
		strings.Join(periods, "") + `</MPD>`
}

// publishRepresentations publishes three segments of every Representation of
// every period of p that names a SegmentTemplate: one that does not is
// addressed some other way and has nothing published.
func publishRepresentations(t *testing.T, p *imdp.ParsedMPD) index.Snapshot {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	var segs []indextest.Seg
	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			for _, rep := range as.Representations {
				if rep.SegTemplate == nil && as.SegTemplate == nil {
					continue
				}
				ref := index.RepRef{PeriodID: period.ID, ASID: as.ID, RepID: rep.ID, MediaType: string(as.MediaType)}
				for no := uint64(1); no <= 3; no++ {
					segs = append(segs, indextest.Segs(ref, index.SegmentState{
						SegNo: no, StartPTS: int64(no-1) * 2000, EndPTS: int64(no) * 2000, Timescale: 1000,
					})...)
				}
			}
		}
	}
	indextest.Publish(t, ci, segs...)
	return ci.Snapshot()
}

var configValue = regexp.MustCompile(`<AudioChannelConfiguration[^>]*value="([^"]*)"`)

// servedConfigurations returns, per period of a served manifest, the values
// of its AudioChannelConfiguration elements in document order.
func servedConfigurations(xml string) [][]string {
	var out [][]string
	for _, block := range strings.Split(xml, "<Period")[1:] {
		var values []string
		for _, m := range configValue.FindAllStringSubmatch(block, -1) {
			values = append(values, m[1])
		}
		out = append(out, values)
	}
	return out
}

// A Period's AudioChannelConfiguration elements are served only when every
// audio Representation the manifest serves in that Period has one, at its
// set or its own: a player may leave a track without a channel count out of
// its default choice, so a partly configured Period is served with none. A
// Period with no served audio Representation serves none, each Period is
// judged on its own, and Labels are served in every case.
func TestChannelConfigurationsAreServedOnlyForACompletePeriod(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		// want is the configuration values served in each Period, in order.
		want [][]string
	}{
		{
			name: "every audio set configured at the set",
			raw: originOf(period("p0", otherSet("video", "v0", ""),
				audioSet("ja", cc("1"), "a0"), audioSet("en", cc("2"), "a1"), otherSet("text", "t0", ""))),
			want: [][]string{{"1", "2"}},
		},
		{
			name: "every audio Representation configured on itself",
			raw: originOf(period("p0", otherSet("video", "v0", ""),
				audioSet("ja", "", "a0:1"), audioSet("en", "", "a1:2", "a2:3"))),
			want: [][]string{{"1", "2", "3"}},
		},
		{
			name: "configured at the set in one, on the Representation in another",
			raw:  originOf(period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1:2"))),
			want: [][]string{{"1", "2"}},
		},
		{
			name: "a set's own configuration speaks for a Representation without one",
			raw:  originOf(period("p0", audioSet("ja", cc("1"), "a0", "a1:2"), audioSet("en", cc("3"), "a2"))),
			want: [][]string{{"1", "2", "3"}},
		},
		{
			name: "one audio set without a configuration, the other at its set",
			raw:  originOf(period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1"))),
			want: [][]string{nil},
		},
		{
			name: "one audio set without a configuration, the other on its Representation",
			raw:  originOf(period("p0", audioSet("ja", "", "a0:1"), audioSet("en", "", "a1"))),
			want: [][]string{nil},
		},
		{
			name: "one of two Representations of a set without a configuration",
			raw:  originOf(period("p0", audioSet("ja", "", "a0:1", "a1"), audioSet("en", "", "a2:2"))),
			want: [][]string{nil},
		},
		{
			name: "only the commentary states one",
			raw:  originOf(period("p0", audioSet("en", "", "a0"), audioSet("ja", cc("1"), "a1"), audioSet("en", "", "a2:2"))),
			want: [][]string{nil},
		},
		{
			name: "a Representation the manifest does not serve has none",
			raw: originOf(period("p0", audioSet("ja", cc("1"), "a0"),
				`<AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en"><Label>L-en</Label>`+
					unservedRep("a1", "")+`<Representation id="a2" codecs="mp4a.40.2" bandwidth="1">`+cc("2")+tmpl("a2")+`</Representation></AdaptationSet>`)),
			want: [][]string{{"1", "2"}},
		},
		{
			name: "a whole audio set the manifest does not serve has none",
			raw: originOf(period("p0", audioSet("ja", cc("1"), "a0"),
				`<AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en"><Label>L-en</Label>`+unservedRep("a1", "")+`</AdaptationSet>`)),
			want: [][]string{{"1"}},
		},
		{
			name: "a Representation the manifest does not serve is the only one with a configuration",
			raw: originOf(period("p0", audioSet("ja", "", "a0"),
				`<AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en"><Label>L-en</Label>`+unservedRep("a1", cc("9"))+`</AdaptationSet>`)),
			want: [][]string{nil},
		},
		{
			name: "a complete Period and an incomplete one",
			raw: originOf(
				period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1:2")),
				period("p1", audioSet("ja", cc("3"), "b0"), audioSet("en", "", "b1"))),
			want: [][]string{{"1", "2"}, nil},
		},
		{
			name: "an incomplete Period and a complete one",
			raw: originOf(
				period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1")),
				period("p1", audioSet("ja", cc("3"), "b0"), audioSet("en", "", "b1:4"))),
			want: [][]string{nil, {"3", "4"}},
		},
		{
			name: "a Period with no audio, a stray configuration on its video",
			raw: originOf(period("p0", otherSet("video", "v0", cc("1")), otherSet("text", "t0", cc("2"))),
				period("p1", audioSet("ja", cc("3"), "b0"))),
			want: [][]string{nil, {"3"}},
		},
		{
			name: "a Period whose audio is all unserved",
			raw: originOf(period("p0", otherSet("video", "v0", cc("1")),
				`<AdaptationSet mimeType="audio/mp4" contentType="audio" lang="en">`+unservedRep("a0", cc("2"))+`</AdaptationSet>`)),
			want: [][]string{nil},
		},
		{
			name: "a stray configuration on video and text in a complete Period is served as before",
			raw: originOf(period("p0", otherSet("video", "v0", cc("1")), audioSet("ja", cc("2"), "a0"),
				otherSet("text", "t0", cc("3")))),
			want: [][]string{{"1", "2", "3"}},
		},
		{
			name: "a stray configuration on video in an incomplete Period is not served",
			raw: originOf(period("p0", otherSet("video", "v0", cc("1")), audioSet("ja", cc("2"), "a0"),
				audioSet("en", "", "a1"), otherSet("text", "t0", cc("3")))),
			want: [][]string{nil},
		},
		{
			name: "video and text without a configuration do not make a Period incomplete",
			raw: originOf(period("p0", otherSet("video", "v0", ""), audioSet("ja", "", "a0:1"),
				otherSet("text", "t0", ""))),
			want: [][]string{{"1"}},
		},
		{
			name: "a source with no configuration",
			raw:  originOf(period("p0", otherSet("video", "v0", ""), audioSet("ja", "", "a0"), audioSet("en", "", "a1"))),
			want: [][]string{nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := imdp.Parse([]byte(tc.raw))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			xml := generateOrFail(t, tc.raw, publishRepresentations(t, p))
			got := servedConfigurations(xml)
			if len(got) != len(tc.want) {
				t.Fatalf("served %d periods, want %d:\n%s", len(got), len(tc.want), xml)
			}
			for i := range got {
				if strings.Join(got[i], ",") != strings.Join(tc.want[i], ",") {
					t.Errorf("period %d serves configurations %v, want %v:\n%s", i, got[i], tc.want[i], xml)
				}
			}
			// Labels are served whatever is decided about the configurations.
			if gotLabels, wantLabels := strings.Count(xml, "<Label>"), strings.Count(tc.raw, "<Label>")-strings.Count(unservedSets(tc.raw), "<Label>"); gotLabels != wantLabels {
				t.Errorf("served %d Labels, want %d:\n%s", gotLabels, wantLabels, xml)
			}
		})
	}
}

// unservedSets returns the AdaptationSets of raw that hold only a
// Representation with no SegmentTemplate, which the manifest leaves out.
func unservedSets(raw string) string {
	var out []string
	for _, block := range regexp.MustCompile(`(?s)<AdaptationSet.*?</AdaptationSet>`).FindAllString(raw, -1) {
		if !strings.Contains(block, "<SegmentTemplate") {
			out = append(out, block)
		}
	}
	return strings.Join(out, "")
}

// The decision follows the origin as it is now: a configuration the origin
// adds makes the Period complete and all of them are served, and one it
// takes away takes them all.
func TestChannelConfigurationsFollowTheCurrentOrigin(t *testing.T) {
	missing := originOf(period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1")))
	added := originOf(period("p0", audioSet("ja", cc("1"), "a0"), audioSet("en", "", "a1:2")))
	for i, tc := range []struct {
		raw  string
		want []string
	}{{missing, nil}, {added, []string{"1", "2"}}, {missing, nil}} {
		p, err := imdp.Parse([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		xml := generateOrFail(t, tc.raw, publishRepresentations(t, p))
		if got := servedConfigurations(xml)[0]; strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("manifest %d serves %v, want %v", i, got, tc.want)
		}
	}
}
