package mpd

import "testing"

// An AdaptationSet's media type comes from its own contentType and mimeType
// first. When those do not decide it, the Representations do: their mimeType,
// or for application/mp4 their codecs, provided every Representation agrees.
func TestAdaptationSetMediaType(t *testing.T) {
	const tmpl = `<SegmentTemplate timescale="1000" duration="2000" media="$Number$.m4s"/>`
	cases := []struct {
		name string
		as   string // the AdaptationSet element, Representations included
		want MediaType
	}{
		{"stpp codecs on the Representation, application/mp4 on the AdaptationSet",
			`<AdaptationSet mimeType="application/mp4"><Representation id="t" bandwidth="1" codecs="stpp">` + tmpl + `</Representation></AdaptationSet>`,
			MediaText},
		{"wvtt codecs and application/mp4 on the Representation",
			`<AdaptationSet><Representation id="t" bandwidth="1" mimeType="application/mp4" codecs="wvtt">` + tmpl + `</Representation></AdaptationSet>`,
			MediaText},
		{"video mimeType on the Representation only",
			`<AdaptationSet><Representation id="v" bandwidth="1" mimeType="video/mp4">` + tmpl + `</Representation></AdaptationSet>`,
			MediaVideo},
		{"audio codecs in application/mp4",
			`<AdaptationSet mimeType="application/mp4"><Representation id="a" bandwidth="1" codecs="mp4a.40.2">` + tmpl + `</Representation><Representation id="b" bandwidth="2" codecs="ec-3">` + tmpl + `</Representation></AdaptationSet>`,
			MediaAudio},
		{"video codecs in application/mp4",
			`<AdaptationSet mimeType="application/mp4"><Representation id="a" bandwidth="1" codecs="avc1.64001f">` + tmpl + `</Representation><Representation id="b" bandwidth="2" codecs="hvc1.1.6.L93.B0">` + tmpl + `</Representation></AdaptationSet>`,
			MediaVideo},
		{"Representations disagree",
			`<AdaptationSet><Representation id="v" bandwidth="1" mimeType="video/mp4">` + tmpl + `</Representation><Representation id="a" bandwidth="1" mimeType="audio/mp4">` + tmpl + `</Representation></AdaptationSet>`,
			MediaUnknown},
		{"one Representation undecided",
			`<AdaptationSet mimeType="application/mp4"><Representation id="t" bandwidth="1" codecs="stpp">` + tmpl + `</Representation><Representation id="x" bandwidth="1">` + tmpl + `</Representation></AdaptationSet>`,
			MediaUnknown},
		{"codecs naming two media types",
			`<AdaptationSet mimeType="application/mp4"><Representation id="m" bandwidth="1" codecs="avc1.64001f,mp4a.40.2">` + tmpl + `</Representation></AdaptationSet>`,
			MediaUnknown},
		{"AdaptationSet contentType overrides the Representation",
			`<AdaptationSet contentType="audio"><Representation id="v" bandwidth="1" mimeType="video/mp4">` + tmpl + `</Representation></AdaptationSet>`,
			MediaAudio},
		{"AdaptationSet mimeType overrides the Representation",
			`<AdaptationSet mimeType="audio/mp4"><Representation id="v" bandwidth="1" mimeType="video/mp4">` + tmpl + `</Representation></AdaptationSet>`,
			MediaAudio},
		{"no Representations",
			`<AdaptationSet mimeType="application/mp4"></AdaptationSet>`,
			MediaUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := `<?xml version="1.0" encoding="utf-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" minBufferTime="PT2S" mediaPresentationDuration="PT4S">
  <Period id="p0">` + tc.as + `</Period>
</MPD>`
			p, err := Parse([]byte(raw))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := p.Periods[0].AdaptationSets[0].MediaType; got != tc.want {
				t.Errorf("MediaType = %q, want %q", got, tc.want)
			}
		})
	}
}
