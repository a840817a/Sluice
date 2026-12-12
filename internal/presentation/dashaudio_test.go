package presentation

import (
	"bytes"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/hlsout"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

func cc(scheme, value string) imdp.ChannelConfiguration {
	return imdp.ChannelConfiguration{SchemeIDURI: scheme, Value: value}
}

func TestQuotable(t *testing.T) {
	for s, want := range map[string]bool{
		"English":         true,
		"English (UK)":    true,
		"日本語（解説）":         true,
		" padded ":        true,
		`say "hi"`:        false,
		"two\nlines":      false,
		"two\rlines":      false,
		"tab\there":       false,
		"bell\a":          false,
		"del\x7f":         false,
		"c1\u0085":        false,
		`back\slash`:      false,
		"zero\u200bwidth": false,
		"bad\xffutf8":     false,
	} {
		if got := quotable(s); got != want {
			t.Errorf("quotable(%q) = %v, want %v", s, got, want)
		}
	}
}

const cfg23003 = "urn:mpeg:dash:23003:3:audio_channel_configuration:2011"

func audioSet(lang, repID string, labels []string, setCC, repCC []imdp.ChannelConfiguration) *imdp.ParsedAdaptationSet {
	as := &imdp.ParsedAdaptationSet{
		MediaType: imdp.MediaAudio, MimeType: "audio/mp4", Lang: lang,
		ChannelConfigurations: setCC,
	}
	for _, l := range labels {
		as.Labels = append(as.Labels, imdp.Label{Text: l})
	}
	rep := mpdRep(repID, 64000, 0, 0, "mp4a.40.2")
	rep.ChannelConfigurations = repCC
	as.Representations = []*imdp.ParsedRepresentation{rep}
	return as
}

func videoSet() *imdp.ParsedAdaptationSet {
	return &imdp.ParsedAdaptationSet{MediaType: imdp.MediaVideo, MimeType: "video/mp4",
		Representations: []*imdp.ParsedRepresentation{mpdRep("v0", 1000000, 160, 90, "avc1.42d00b")}}
}

func tracksOf(sets ...*imdp.ParsedAdaptationSet) Tracks {
	return TracksFromMPD(&imdp.ParsedMPD{Periods: []*imdp.ParsedPeriod{{ID: "0",
		AdaptationSets: append([]*imdp.ParsedAdaptationSet{videoSet()}, sets...)}}})
}

func names(tr Tracks) []string {
	var out []string
	for _, r := range tr.Renditions {
		out = append(out, r.Name)
	}
	return out
}

func eq(a, b []string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }

func TestRenditionNameFromLabel(t *testing.T) {
	one := []imdp.ChannelConfiguration{cc(cfg23003, "1")}
	for name, tc := range map[string]struct {
		labels []string
		lang   string
		want   string
	}{
		"label":                  {[]string{"English"}, "en", "English"},
		"first of several":       {[]string{"English", "Anglais"}, "en", "English"},
		"no label uses language": {nil, "en", "en"},
		"no label no language":   {nil, "", "a0"},
		"quote falls back":       {[]string{`The "best"`}, "en", "en"},
		"newline falls back":     {[]string{"English\ncommentary"}, "en", "en"},
		"CR falls back":          {[]string{"English\r"}, "en", "en"},
		"unusable first only":    {[]string{`bad"`, "Good"}, "en", "en"},
		"non-ASCII":              {[]string{"日本語（解説）"}, "ja", "日本語（解説）"},
		"whitespace kept":        {[]string{"  English "}, "en", "  English "},
	} {
		tr := tracksOf(audioSet(tc.lang, "a0", tc.labels, one, nil))
		if len(tr.Renditions) != 1 || tr.Renditions[0].Name != tc.want {
			t.Errorf("%s: names = %q, want %q", name, names(tr), tc.want)
		}
		if r := tr.Renditions[0]; r.Language != tc.lang || !r.Default || r.GroupID != "audio" {
			t.Errorf("%s: rendition = %+v", name, r)
		}
	}
}

func master(tr Tracks) string {
	return string(hlsout.Master(tr.Variants, hlsout.MasterOptions{
		GatewayBaseURL: "http://gw", ChannelID: "ch", Renditions: tr.Renditions}))
}

func TestMasterWithoutLabelsOrChannelsIsUnchanged(t *testing.T) {
	tr := tracksOf(audioSet("en", "a0", nil, nil, nil), audioSet("", "a1", nil, nil, nil))
	want := "#EXTM3U\n#EXT-X-VERSION:3\n" +
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="en",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="http://gw/v1/channels/ch/media/a0.m3u8"` + "\n" +
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="a1",URI="http://gw/v1/channels/ch/media/a1.m3u8"` + "\n" +
		`#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=160x90,CODECS="avc1.42d00b",AUDIO="audio"` + "\n" +
		"http://gw/v1/channels/ch/media/v0.m3u8\n"
	if got := master(tr); !bytes.Equal([]byte(got), []byte(want)) {
		t.Errorf("master =\n%s\nwant\n%s", got, want)
	}
}

func TestMasterSameLabelSameName(t *testing.T) {
	tr := tracksOf(audioSet("en", "a0", []string{"English"}, nil, nil), audioSet("en", "a1", []string{"English"}, nil, nil))
	if got := names(tr); !eq(got, []string{"English", "English"}) {
		t.Errorf("names = %q", got)
	}
	tr = tracksOf(audioSet("en", "a0", nil, nil, nil), audioSet("en", "a1", nil, nil, nil))
	if got := names(tr); !eq(got, []string{"en", "en"}) {
		t.Errorf("names without labels = %q", got)
	}
}

func TestHLSMasterPassthroughUnchanged(t *testing.T) {
	tr := Tracks{Renditions: nil}
	tr.Renditions = append(tr.Renditions, tracksOf(audioSet("en", "a0", nil, nil, nil)).Renditions...)
	tr.Renditions[0].Name, tr.Renditions[0].Channels = "Eng", "2"
	tr.Renditions[0].Language = "en"
	got := master(tr)
	want := `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Eng",LANGUAGE="en",CHANNELS="2",DEFAULT=YES,AUTOSELECT=YES,URI="http://gw/v1/channels/ch/media/a0.m3u8"` + "\n"
	if !strings.Contains(got, want) {
		t.Errorf("master = %s", got)
	}
}
