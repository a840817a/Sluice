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

func TestChannelCountOf(t *testing.T) {
	const (
		n23003 = "urn:mpeg:dash:23003:3:audio_channel_configuration:2011"
		cicp   = "urn:mpeg:mpegB:cicp:ChannelConfiguration"
		dTag   = "tag:dolby.com,2014:dash:audio_channel_configuration:2011"
		dURN   = "urn:dolby:dash:audio_channel_configuration:2011"
	)
	cases := []struct {
		scheme, value string
		want          int
	}{
		{n23003, "1", 1}, {n23003, "2", 2}, {n23003, "6", 6}, {n23003, "64", 64},
		{n23003, "0", 0}, {n23003, "65", 0}, {n23003, "", 0}, {n23003, "two", 0},
		{n23003, "-2", 0}, {n23003, "2.0", 0}, {n23003, " 2", 0}, {n23003, "256", 0},
		{cicp, "1", 1}, {cicp, "2", 2}, {cicp, "3", 3}, {cicp, "4", 4}, {cicp, "5", 5},
		{cicp, "6", 6}, {cicp, "7", 8}, {cicp, "8", 2}, {cicp, "9", 3}, {cicp, "10", 4},
		{cicp, "11", 7}, {cicp, "12", 8}, {cicp, "13", 24}, {cicp, "14", 8},
		{cicp, "15", 12}, {cicp, "16", 10}, {cicp, "17", 12}, {cicp, "18", 14},
		{cicp, "19", 12}, {cicp, "20", 14},
		{cicp, "0", 0}, {cicp, "21", 0}, {cicp, "255", 0}, {cicp, "", 0}, {cicp, "x", 0},
		{dTag, "F801", 6}, {dURN, "F801", 6}, {dTag, "A000", 2}, {dTag, "4000", 1},
		{dTag, "8000", 1}, {dTag, "2000", 1}, {dTag, "0001", 1}, {dTag, "0002", 1},
		{dTag, "0004", 2}, {dTag, "0008", 1}, {dTag, "0010", 2}, {dTag, "0020", 2},
		{dTag, "0040", 2}, {dTag, "0080", 1}, {dTag, "0100", 1}, {dTag, "0200", 2},
		{dTag, "0400", 2}, {dTag, "0800", 1}, {dTag, "1000", 1},
		{dURN, "FFFF", 22}, {dURN, "f801", 6},
		{dTag, "0000", 0}, {dTag, "", 0}, {dTag, "F80", 0}, {dTag, "00F801", 0},
		{dTag, "F8G1", 0}, {dTag, "+F80", 0},
		{"urn:example:other", "2", 0}, {"", "2", 0},
		{"urn:mpeg:dash:outputChannelPositionList:2012", "L R", 0},
	}
	for _, c := range cases {
		if got := channelCountOf(cc(c.scheme, c.value)); got != c.want {
			t.Errorf("channelCountOf(%q, %q) = %d, want %d", c.scheme, c.value, got, c.want)
		}
	}
}

func TestAudioChannelCountOrder(t *testing.T) {
	unknown := cc("urn:example:other", "6")
	two := cc("urn:mpeg:dash:23003:3:audio_channel_configuration:2011", "2")
	six := cc("urn:mpeg:dash:23003:3:audio_channel_configuration:2011", "6")
	bad := cc("urn:mpeg:dash:23003:3:audio_channel_configuration:2011", "0")
	for name, tc := range map[string]struct {
		lists [][]imdp.ChannelConfiguration
		want  int
	}{
		"none":                      {nil, 0},
		"empty lists":               {[][]imdp.ChannelConfiguration{nil, nil}, 0},
		"first unknown, second not": {[][]imdp.ChannelConfiguration{{unknown, two}}, 2},
		"first invalid, second not": {[][]imdp.ChannelConfiguration{{bad, six}}, 6},
		"first known wins":          {[][]imdp.ChannelConfiguration{{two, six}}, 2},
		"representation beats set":  {[][]imdp.ChannelConfiguration{{two}, {six}}, 2},
		"set when rep has none":     {[][]imdp.ChannelConfiguration{nil, {six}}, 6},
		"set when rep unknown":      {[][]imdp.ChannelConfiguration{{unknown}, {six}}, 6},
		"nothing known":             {[][]imdp.ChannelConfiguration{{unknown}, {bad}}, 0},
	} {
		if got := audioChannelCount(tc.lists...); got != tc.want {
			t.Errorf("%s: got %d, want %d", name, got, tc.want)
		}
	}
}

const cfg23003 = "urn:mpeg:dash:23003:3:audio_channel_configuration:2011"

// audioSet is an audio AdaptationSet of one Representation.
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

func channels(tr Tracks) []string {
	var out []string
	for _, r := range tr.Renditions {
		out = append(out, r.Channels)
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
		"CR falls back":          {[]string{"Eng\rlish"}, "en", "en"},
		"unusable first only":    {[]string{`bad"`, "Good"}, "en", "en"},
		"non-ASCII":              {[]string{"日本語（解説）"}, "ja", "日本語（解説）"},
		"spaces trimmed":         {[]string{"  English "}, "en", "English"},
		"pretty-printed":         {[]string{"\n\t\t\tEnglish commentary\n\t\t"}, "en", "English commentary"},
		"leading U+3000 trimmed": {[]string{"\u3000\u3000English\u3000"}, "en", "English"},
		"NBSP trimmed":           {[]string{"\u00a0English\u00a0"}, "en", "English"},
		"white space only":       {[]string{" \n\t "}, "en", "en"},
		"inner newline":          {[]string{"English\n  commentary"}, "en", "en"},
		"inner tab":              {[]string{"English\tcommentary"}, "en", "en"},
		"quote after trimming":   {[]string{"  \"English\"  "}, "en", "en"},
		"inner U+3000 kept":      {[]string{" 日本語\u3000解説 "}, "ja", "日本語\u3000解説"},
		"usable only trimmed":    {[]string{"English\n"}, "en", "English"},
		"backslash":              {[]string{`back\slash`}, "en", `back\slash`},
		"ideographic space":      {[]string{"日本語\u3000解説"}, "ja", "日本語\u3000解説"},
		"empty falls back":       {[]string{""}, "en", "en"},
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

func TestRenditionChannelsAllOrNone(t *testing.T) {
	two := []imdp.ChannelConfiguration{cc(cfg23003, "2")}
	six := []imdp.ChannelConfiguration{cc("urn:mpeg:mpegB:cicp:ChannelConfiguration", "6")}
	odd := []imdp.ChannelConfiguration{cc("urn:example:other", "2")}
	for name, tc := range map[string]struct {
		sets []*imdp.ParsedAdaptationSet
		want []string
	}{
		"all at set level": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, two, nil), audioSet("ja", "a1", nil, six, nil)}, []string{"2", "6"}},
		"all at representation level": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, nil, two), audioSet("ja", "a1", nil, nil, six)}, []string{"2", "6"}},
		"mixed levels": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, two, nil), audioSet("ja", "a1", nil, nil, six)}, []string{"2", "6"}},
		"representation beats set": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, two, six)}, []string{"6"}},
		"one unknown scheme": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, two, nil), audioSet("ja", "a1", nil, odd, nil)}, []string{"", ""}},
		"one missing": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, two, nil), audioSet("ja", "a1", nil, nil, nil)}, []string{"", ""}},
		"first missing": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, nil, nil), audioSet("ja", "a1", nil, two, nil)}, []string{"", ""}},
		"none": {[]*imdp.ParsedAdaptationSet{
			audioSet("en", "a0", nil, nil, nil)}, []string{""}},
	} {
		if got := channels(tracksOf(tc.sets...)); !eq(got, tc.want) {
			t.Errorf("%s: channels = %q, want %q", name, got, tc.want)
		}
	}
}

// A Representation repeated in a later Period is listed once, as the first
// Period describes it, and only the listed renditions decide all-or-none.
func TestRenditionChannelsFollowListedPeriod(t *testing.T) {
	two := []imdp.ChannelConfiguration{cc(cfg23003, "2")}
	p0 := &imdp.ParsedPeriod{ID: "0", AdaptationSets: []*imdp.ParsedAdaptationSet{
		videoSet(), audioSet("en", "a0", []string{"First"}, two, nil)}}
	p1 := &imdp.ParsedPeriod{ID: "1", AdaptationSets: []*imdp.ParsedAdaptationSet{
		videoSet(), audioSet("en", "a0", []string{"Second"}, nil, nil)}}
	tr := TracksFromMPD(&imdp.ParsedMPD{Periods: []*imdp.ParsedPeriod{p0, p1}})
	if len(tr.Renditions) != 1 || tr.Renditions[0].Name != "First" || tr.Renditions[0].Channels != "2" {
		t.Errorf("renditions = %+v, want the first Period's description", tr.Renditions)
	}
	p2 := &imdp.ParsedPeriod{ID: "2", AdaptationSets: []*imdp.ParsedAdaptationSet{
		videoSet(), audioSet("en", "a0", nil, two, nil), audioSet("ja", "a1", nil, nil, nil)}}
	tr = TracksFromMPD(&imdp.ParsedMPD{Periods: []*imdp.ParsedPeriod{p0, p2}})
	if got := channels(tr); !eq(got, []string{"", ""}) {
		t.Errorf("a rendition a later Period adds without a count: channels = %q, want none", got)
	}
}

func master(tr Tracks) string {
	return string(hlsout.Master(tr.Variants, hlsout.MasterOptions{
		GatewayBaseURL: "http://gw", ChannelID: "ch", Renditions: tr.Renditions}))
}

func TestMasterAudioLines(t *testing.T) {
	one := []imdp.ChannelConfiguration{cc(cfg23003, "1")}
	tr := tracksOf(
		audioSet("en", "a0", []string{"English"}, one, nil),
		audioSet("ja", "a1", []string{"日本語（解説）"}, one, nil),
		audioSet("en", "a2", []string{`bad"`}, one, nil))
	got := master(tr)
	for _, want := range []string{
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",LANGUAGE="en",CHANNELS="1",DEFAULT=YES,AUTOSELECT=YES,URI="http://gw/v1/channels/ch/media/a0.m3u8"` + "\n",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="日本語（解説）",LANGUAGE="ja",CHANNELS="1",URI="http://gw/v1/channels/ch/media/a1.m3u8"` + "\n",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="en",LANGUAGE="en",CHANNELS="1",URI="http://gw/v1/channels/ch/media/a2.m3u8"` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("master lacks %q:\n%s", want, got)
		}
	}
	// The channel count is not repeated on the variants.
	if strings.Contains(got, "STREAM-INF") && strings.Count(got, "CHANNELS") != 3 {
		t.Errorf("CHANNELS appears %d times, want 3:\n%s", strings.Count(got, "CHANNELS"), got)
	}
}

// A source with neither Label nor channel configuration is served as before.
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

// A Label is written as the NAME as it is, whatever the playlist writer's %q
// would have escaped.
func TestMasterNameWrittenAsItIs(t *testing.T) {
	tr := tracksOf(
		audioSet("ja", "a0", []string{"日本語\u3000解説"}, nil, nil),
		audioSet("en", "a1", []string{`back\slash`}, nil, nil),
		audioSet("en", "a2", []string{"x,CHANNELS=9\u200b"}, nil, nil))
	got := master(tr)
	for _, want := range []string{
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="日本語` + "\u3000" + `解説",LANGUAGE="ja",DEFAULT=YES,AUTOSELECT=YES,URI="http://gw/v1/channels/ch/media/a0.m3u8"` + "\n",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="back\slash",LANGUAGE="en",URI="http://gw/v1/channels/ch/media/a1.m3u8"` + "\n",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="x,CHANNELS=9` + "\u200b" + `",LANGUAGE="en",URI="http://gw/v1/channels/ch/media/a2.m3u8"` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("master lacks %q:\n%s", want, got)
		}
	}
}

// A pretty-printed Label is written as its text alone, on one line.
func TestMasterTrimsLabelWhiteSpace(t *testing.T) {
	tr := tracksOf(
		audioSet("en", "a0", []string{"\n\t\t\tEnglish\n\t\t"}, nil, nil),
		audioSet("ja", "a1", []string{"\u3000日本語\u3000解説\u3000"}, nil, nil))
	got := master(tr)
	for _, want := range []string{
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="http://gw/v1/channels/ch/media/a0.m3u8"` + "\n",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="日本語` + "\u3000" + `解説",LANGUAGE="ja",URI="http://gw/v1/channels/ch/media/a1.m3u8"` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("master lacks %q:\n%s", want, got)
		}
	}
}

// Two renditions that state one Label get one NAME: nothing makes them
// distinct, as nothing does for two of one language.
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

// An HLS source's renditions keep the NAME and CHANNELS they were discovered
// with, whatever they hold.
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

// outsideQuotes is line with the text of its quoted strings (and the escapes
// in them) left out, so what is left is the attribute list itself.
func outsideQuotes(line string) string {
	var b strings.Builder
	in := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case in && c == '\\':
			i++
		case c == '"':
			in = !in
			b.WriteByte(c)
		case !in:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// An origin's lang or id, used as NAME when there is no Label, cannot break
// the master: every line is a tag or a URI, and each rendition has one line.
func TestMasterLinesSurviveHostileFallbackNames(t *testing.T) {
	for name, set := range map[string]*imdp.ParsedAdaptationSet{
		"lang with LF":    audioSet("en\n#EXT-X-ENDLIST", "a0", nil, nil, nil),
		"lang with quote": audioSet(`en",URI="x`, "a0", nil, nil, nil),
		"id with LF":      audioSet("", "a\n#EXT-X-ENDLIST", nil, nil, nil),
		"id with quote":   audioSet("", `a",URI="x`, nil, nil, nil),
		"label with LF":   audioSet("en", "a0", []string{"x\n#EXT-X-ENDLIST"}, nil, nil),
	} {
		tr := tracksOf(set)
		got := master(tr)
		media := 0
		for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
			switch {
			case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
				media++
				if strings.Count(outsideQuotes(line), ",URI=") != 1 {
					t.Errorf("%s: the line has more than one URI: %q", name, line)
				}
			case strings.HasPrefix(line, "#EXTM3U"), strings.HasPrefix(line, "#EXT-X-VERSION"), strings.HasPrefix(line, "#EXT-X-STREAM-INF:"), strings.HasPrefix(line, "http://gw/"):
			default:
				t.Errorf("%s: stray line %q in\n%s", name, line, got)
			}
		}
		if media != len(tr.Renditions) {
			t.Errorf("%s: %d EXT-X-MEDIA lines for %d renditions:\n%s", name, media, len(tr.Renditions), got)
		}
	}
}
