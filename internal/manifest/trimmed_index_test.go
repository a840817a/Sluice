package manifest

import (
	"regexp"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
)

// A manifest served from an index that was trimmed lists exactly the
// segments the index kept: the run starts at the first kept segment, with
// its number and its presentationTimeOffset, and its count is what is left.
func TestManifestOfATrimmedIndexListsTheKeptSegments(t *testing.T) {
	p, err := imdp.Parse([]byte(templateOrigin))
	if err != nil {
		t.Fatal(err)
	}
	ref := index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: index.MediaVideo}
	build := func(through uint64) string {
		ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{Trims: true})
		for n := uint64(1); n <= 9; n++ {
			start := int64(n-1) * 360000
			ci.Commit(ref, index.SegmentState{SegNo: n, StartPTS: start, EndPTS: start + 360000, Timescale: 90000, Path: "/data/ch1/v0/x.m4s"})
		}
		if through > 0 {
			ci.TrimRep(ref, through)
		}
		out, err := Generate(p, ci.Snapshot(), GeneratorConfig{Mode: ModeVOD, GatewayBaseURL: "https://gw.example.com", ChannelID: "ch1"})
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	// attr is what re captures, or "" when the manifest has no such thing.
	attr := func(xml, re string) string {
		if m := regexp.MustCompile(re).FindStringSubmatch(xml); m != nil {
			return m[1]
		}
		return ""
	}
	for _, tc := range []struct {
		name                         string
		through                      uint64
		start, offset, first, repeat string
	}{
		{"untrimmed", 0, "1", "", "0", "8"},
		{"four removed", 4, "5", "1440000", "1440000", "4"},
		{"all but the newest", 8, "9", "2880000", "2880000", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xml := build(tc.through)
			if got := attr(xml, `startNumber="(\d+)"`); got != tc.start {
				t.Errorf("startNumber = %s, want %s", got, tc.start)
			}
			if got := attr(xml, `presentationTimeOffset="(\d+)"`); got != tc.offset {
				t.Errorf("presentationTimeOffset = %s, want %s", got, tc.offset)
			}
			if got := attr(xml, `<S [^>]*?t="(\d+)"`); got != tc.first {
				t.Errorf("first entry t = %s, want %s", got, tc.first)
			}
			if tc.repeat == "" {
				if regexp.MustCompile(`<S [^>]*r=`).MatchString(xml) {
					t.Errorf("one segment left, yet the entry repeats:\n%s", xml)
				}
			} else if got := attr(xml, `<S [^>]*?r="(\d+)"`); got != tc.repeat {
				t.Errorf("entry repeat = %s, want %s", got, tc.repeat)
			}
		})
	}
}
