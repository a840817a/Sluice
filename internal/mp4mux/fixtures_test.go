package mp4mux

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
)

const fixtureDir = "../../testdata/cenc/clear"

type fixtureTrack struct {
	name     string
	dir      string
	segments int
}

var fixtureTracks = []fixtureTrack{
	{"video", "video/avc1", 4},
	{"audio", "audio/und/mp4a.40.2", 5},
}

func readFixture(t testing.TB, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{fixtureDir}, parts...)...))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return b
}

// fixtureSegments returns a fixture track's init and segment bytes.
func fixtureSegments(t testing.TB, ft fixtureTrack) (init []byte, segs [][]byte) {
	t.Helper()
	init = readFixture(t, ft.dir, "init.mp4")
	for n := 1; n <= ft.segments; n++ {
		segs = append(segs, readFixture(t, ft.dir, fmt.Sprintf("seg-%d.m4s", n)))
	}
	return init, segs
}

func fixtureTrackOf(t testing.TB, ft fixtureTrack, stretch func(i int) int) Track {
	t.Helper()
	init, segs := fixtureSegments(t, ft)
	var fs []FMP4Segment
	for i, s := range segs {
		st := 0
		if stretch != nil {
			st = stretch(i)
		}
		fs = append(fs, FMP4Segment{Stretch: st, Load: bytesLoader(s)})
	}
	return singleTrack(t, init, fs)
}

// bytesLoader returns a loader for in-memory segment bytes.
func bytesLoader(b []byte) func(context.Context, bool) ([]byte, error) {
	return func(context.Context, bool) ([]byte, error) { return b, nil }
}

// oneInit parses the init segment of a single-track fixture.
func oneInit(t testing.TB, data []byte) *Init {
	t.Helper()
	ins, err := ParseInits(data)
	if err != nil || len(ins) != 1 {
		t.Fatalf("ParseInits = %d tracks, %v; want one track", len(ins), err)
	}
	return ins[0]
}

// singleTrack returns the Track of a single-track fixture Representation,
// built the way production builds one: NewFMP4Tracks with the init's own
// handler as the only role.
func singleTrack(t testing.TB, init []byte, fs []FMP4Segment) Track {
	t.Helper()
	trs, err := NewFMP4Tracks(init, fs, []string{oneInit(t, init).Spec.Handler})
	if err != nil {
		t.Fatalf("NewFMP4Tracks: %v", err)
	}
	return trs[0]
}

// mux plans and writes tracks into memory.
func mux(t testing.TB, tracks ...Track) ([]byte, *Layout) {
	t.Helper()
	l, err := Plan(context.Background(), tracks)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var buf bytes.Buffer
	n, err := l.WriteTo(context.Background(), &buf, nil)
	if err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if n != int64(buf.Len()) || n != l.Size() {
		t.Fatalf("WriteTo returned %d, wrote %d, Size %d", n, buf.Len(), l.Size())
	}
	return buf.Bytes(), l
}

func readOut(t testing.TB, data []byte) *mp4muxtest.File {
	t.Helper()
	f, err := mp4muxtest.Read(data)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	return f
}

func TestMuxFixtures(t *testing.T) {
	var tracks []Track
	var want []*mp4muxtest.Track
	for _, ft := range fixtureTracks {
		tracks = append(tracks, fixtureTrackOf(t, ft, nil))
		init, segs := fixtureSegments(t, ft)
		src, err := mp4muxtest.ReadFragmented(init, segs...)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, src)
	}
	data, _ := mux(t, tracks...)
	got := readOut(t, data)
	if len(got.Tracks) != 2 {
		t.Fatalf("%d tracks", len(got.Tracks))
	}
	for i, tr := range got.Tracks {
		src := want[i]
		t.Logf("%s: %d samples, %d chunks, end %.3fs edits %v", tr.Handler, len(tr.Samples), tr.Chunks, tr.End(), tr.Edits)
		if len(tr.Samples) != len(src.Samples) {
			t.Fatalf("track %d: %d samples, want %d", i, len(tr.Samples), len(src.Samples))
		}
		for k, s := range tr.Samples {
			w := src.Samples[k]
			if !bytes.Equal(s.Data, w.Data) || s.Dur != w.Dur || s.CTSOff != w.CTSOff || s.Sync != w.Sync || s.DTS != w.DTS-src.Samples[0].DTS {
				t.Fatalf("track %d sample %d differs: got dts=%d dur=%d cts=%d sync=%v, want dts=%d dur=%d cts=%d sync=%v",
					i, k, s.DTS, s.Dur, s.CTSOff, s.Sync, w.DTS, w.Dur, w.CTSOff, w.Sync)
			}
		}
	}
}

// ffmpegTool finds ffprobe/ffmpeg (a local tool; the tests that use it are
// skipped where it is missing).
func ffmpegTool(t testing.TB, name string) string {
	t.Helper()
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	if p := filepath.Join("/opt/homebrew/bin", name); fileExists(p) {
		return p
	}
	t.Skipf("%s not found", name)
	return ""
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func writeTemp(t testing.TB, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "out.mp4")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFixturesPassFFmpeg(t *testing.T) {
	ffprobe, ffmpeg := ffmpegTool(t, "ffprobe"), ffmpegTool(t, "ffmpeg")
	data, _ := mux(t, fixtureTrackOf(t, fixtureTracks[0], nil), fixtureTrackOf(t, fixtureTracks[1], nil))
	p := writeTemp(t, data)

	out, err := exec.Command(ffprobe, "-v", "error", "-show_packets", "-show_entries", "packet=stream_index,pts_time,dts_time,duration_time,flags", "-of", "csv", p).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe -show_packets: %v\n%s", err, out)
	}
	var v, a int
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		switch {
		case strings.HasPrefix(l, "packet,0,"):
			v++
		case strings.HasPrefix(l, "packet,1,"):
			a++
		default:
			t.Errorf("unexpected ffprobe output: %q", l)
		}
	}
	if v != 48 || a != 95 {
		t.Errorf("ffprobe sees %d video and %d audio packets, want 48 and 95", v, a)
	}

	out, err = exec.Command(ffmpeg, "-v", "error", "-i", p, "-f", "null", "-").CombinedOutput()
	if err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("ffmpeg decode: %v\n%s", err, out)
	}

	out, err = exec.Command(ffprobe, "-v", "error", "-show_entries", "stream=codec_type,duration:format=duration", "-of", "json", p).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v\n%s", err, out)
	}
	var info struct {
		Streams []struct {
			Type     string `json:"codec_type"`
			Duration string `json:"duration"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		t.Fatal(err)
	}
	for _, s := range info.Streams {
		d, _ := strconv.ParseFloat(s.Duration, 64)
		want := map[string]float64{"video": 2.0, "audio": 97024.0 / 48000}[s.Type]
		if math.Abs(d-want) > 0.001 {
			t.Errorf("%s duration %s, want %.3f", s.Type, s.Duration, want)
		}
	}
	if d, _ := strconv.ParseFloat(info.Format.Duration, 64); math.Abs(d-97024.0/48000) > 0.001 {
		t.Errorf("format duration %s, want %.3f", info.Format.Duration, 97024.0/48000)
	}
}

func ffmpegPath() string {
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	if p := "/opt/homebrew/bin/ffmpeg"; fileExists(p) {
		return p
	}
	return ""
}

// checkFFmpeg decodes data end to end and fails on any ffmpeg complaint.
func checkFFmpeg(t testing.TB, data []byte) {
	t.Helper()
	p := writeTemp(t, data)
	out, err := exec.Command(ffmpegPath(), "-v", "error", "-i", p, "-f", "null", "-").CombinedOutput()
	if err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
}
