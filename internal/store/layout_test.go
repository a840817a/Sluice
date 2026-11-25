package store

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseSegmentFile(t *testing.T) {
	tests := []struct {
		name      string
		wantSegNo uint64
		wantFmt   Format
		wantOK    bool
	}{
		{"123.m4s", 123, FormatFMP4, true},
		{"000000001.m4s", 1, FormatFMP4, true},
		{"456.ts", 456, FormatTS, true},
		{"0.ts", 0, FormatTS, true},

		// Not segments.
		{"init.mp4", 0, FormatFMP4, false},
		{"123.mp4", 0, FormatFMP4, false},
		{"123", 0, FormatFMP4, false},
		{"abc.ts", 0, FormatFMP4, false},
		{".m4s", 0, FormatFMP4, false},
		{"", 0, FormatFMP4, false},
		{"12.3.ts", 0, FormatFMP4, false},
		{"-1.ts", 0, FormatFMP4, false},
	}

	for _, tc := range tests {
		segNo, f, ok := ParseSegmentFile(tc.name)
		if ok != tc.wantOK {
			t.Errorf("ParseSegmentFile(%q) ok = %v, want %v", tc.name, ok, tc.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if segNo != tc.wantSegNo || f != tc.wantFmt {
			t.Errorf("ParseSegmentFile(%q) = (%d, %v), want (%d, %v)",
				tc.name, segNo, f, tc.wantSegNo, tc.wantFmt)
		}
	}
}

func TestSegmentPathRoundTrips(t *testing.T) {
	// The path builder and the filename parser must agree, since the rebuilder
	// and cleanup scanner discover on disk what the processor wrote.
	for _, f := range formats {
		p := RepLocation{DataDir: "/data", ChannelID: "ch1", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "720p"}.SegmentPath(42, f.Ext())
		base := p[len("/data/ch1/periods/p0/video_0/720p/"):]
		segNo, got, ok := ParseSegmentFile(base)
		if !ok {
			t.Fatalf("ParseSegmentFile(%q) failed for format %v", base, f)
		}
		if segNo != 42 || got != f {
			t.Errorf("round trip for %v = (%d, %v), want (42, %v)", f, segNo, got, f)
		}
	}
}

// The layout on disk is what a rebuild after an upgrade reads back, so its
// shape must not drift. Positional AdaptationSet IDs encode as themselves.
func TestRepLocationLayout(t *testing.T) {
	l := RepLocation{DataDir: "/data", ChannelID: "ch1", PeriodID: "p0", MediaType: "video", ASID: "0", RepID: "720p"}
	for got, want := range map[string]string{
		l.SegmentPath(7, ExtFMP4): "/data/ch1/periods/p0/video_0/720p/7.m4s",
		l.InitPath():              "/data/ch1/periods/p0/video_0/720p/init.mp4",
		l.SidecarPath():           "/data/ch1/periods/p0/video_0/720p/segments.jsonl",
	} {
		if got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
	}
}

// What RepLocation writes, ScanChannel must read back under the same IDs,
// including the IDs the encoding exists for (ADR-0006).
func TestScanChannelReadsBackWhatRepLocationWrote(t *testing.T) {
	data := t.TempDir()
	written := []RepLocation{
		{PeriodID: "", MediaType: "video", ASID: "0", RepID: "720p"},
		{PeriodID: "", MediaType: "audio", ASID: "1", RepID: "a/b"},
		{PeriodID: "p:1", MediaType: "video", ASID: "0", RepID: ".."},
		{PeriodID: "p:1", MediaType: "text", ASID: "x_y/z", RepID: "en"},
		// Encodes as "~Pz8_": the separator also appears inside the ID.
		{PeriodID: "p:1", MediaType: "text", ASID: "???", RepID: "fr"},
	}
	for i := range written {
		written[i].DataDir, written[i].ChannelID = data, "ch1"
		if err := os.MkdirAll(written[i].Dir(), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	periods, err := ScanChannel(data, "ch1")
	if err != nil {
		t.Fatal(err)
	}
	var got []RepLocation
	for _, p := range periods {
		for _, as := range p.AdaptationSets {
			for _, l := range as.Reps {
				if l.PeriodID != p.ID || l.ASID != as.ID || l.MediaType != as.MediaType {
					t.Errorf("%+v sits under period %q AS %q %q", l, p.ID, as.ID, as.MediaType)
				}
				got = append(got, l)
			}
		}
	}
	if !sameLocations(got, written) {
		t.Errorf("scanned %+v\nwant     %+v", got, written)
	}
}

func sameLocations(a, b []RepLocation) bool {
	set := func(ls []RepLocation) map[RepLocation]int {
		m := map[RepLocation]int{}
		for _, l := range ls {
			m[l]++
		}
		return m
	}
	return reflect.DeepEqual(set(a), set(b))
}

// A directory whose name is not an encoded ID, such as a raw ID written
// before the encoding existed, is skipped with a warning naming it
// (ADR-0012); the channel's other directories still read back.
func TestScanChannelSkipsNonCanonicalDirectory(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	data := t.TempDir()
	good := RepLocation{DataDir: data, ChannelID: "ch1", PeriodID: "p1", MediaType: "video", ASID: "0", RepID: "v0"}
	raw := filepath.Join(PeriodsDir(data, "ch1"), "p:1", "video_0", "v0")
	for _, dir := range []string{good.Dir(), raw} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	periods, err := ScanChannel(data, "ch1")
	if err != nil {
		t.Fatal(err)
	}
	want := []PeriodDir{{ID: "p1", AdaptationSets: []ASDir{{ID: "0", MediaType: "video", Reps: []RepLocation{good}}}}}
	if !reflect.DeepEqual(periods, want) {
		t.Errorf("scanned %+v, want %+v", periods, want)
	}
	skipped := filepath.Join(PeriodsDir(data, "ch1"), "p:1")
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), skipped) {
		t.Errorf("logged %d warnings, want one naming %s:\n%s", n, skipped, logs.String())
	}
}

// Empty directories are reported, files and names the layout never writes
// are skipped, and a channel with no media has no periods.
func TestScanChannelShape(t *testing.T) {
	data := t.TempDir()
	if got, err := ScanChannel(data, "none"); got != nil || err != nil {
		t.Fatalf("channel with no media: %+v, %v; want nil, nil", got, err)
	}
	base := PeriodsDir(data, "ch1")
	for _, dir := range []string{"0/video_0", "1", "0/novideo", "2/video_0", "3/audio_1/a0"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"stray", "0/stray", "0/video_0/stray"} {
		if err := os.WriteFile(filepath.Join(base, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A period or AdaptationSet that cannot be read is still reported.
	for _, dir := range []string{"2", "3/audio_1"} {
		unreadable := filepath.Join(base, dir)
		if err := os.Chmod(unreadable, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(unreadable, 0o755) })
		if _, err := os.ReadDir(unreadable); err == nil {
			t.Skip("running with permissions that read a mode-0 directory")
		}
	}
	got, err := ScanChannel(data, "ch1")
	if err != nil {
		t.Fatal(err)
	}
	want := []PeriodDir{
		{ID: "0", AdaptationSets: []ASDir{{ID: "0", MediaType: "video"}}},
		{ID: "1"},
		{ID: "2"},
		{ID: "3", AdaptationSets: []ASDir{{ID: "1", MediaType: "audio"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("scanned %+v, want %+v", got, want)
	}
}

// A playlist or manifest in the channel directory names files below it with
// forward slashes, and never a file outside it.
func TestRelativeToChannel(t *testing.T) {
	dir := filepath.Join("data", "ch")
	for _, tc := range []struct {
		path, want string
		ok         bool
	}{
		{filepath.Join(dir, "periods", "0", "video_0", "v0", "1.m4s"), "periods/0/video_0/v0/1.m4s", true},
		{filepath.Join("data", "other", "1.m4s"), "", false},
		{filepath.Join("data", "ch", "..", "..", "etc", "passwd"), "", false},
	} {
		got, err := RelativeToChannel(tc.path, dir)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("RelativeToChannel(%q) = %q, %v; want %q, ok %v", tc.path, got, err, tc.want, tc.ok)
		}
	}
}
