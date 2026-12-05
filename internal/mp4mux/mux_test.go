package mp4mux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
)

func muxMem(t testing.TB, tracks ...*memTrack) (*mp4muxtest.File, []byte) {
	t.Helper()
	var ts []Track
	for _, m := range tracks {
		ts = append(ts, m)
	}
	data, _ := mux(t, ts...)
	return readOut(t, data), data
}

// allSamples flattens a memTrack's samples with their source decode times.
func allSamples(m *memTrack) (out []Sample, data [][]byte, dts []int64, stretch []int) {
	for i, f := range m.frags {
		d := f.BaseDTS
		for _, s := range f.Samples {
			out = append(out, s)
			data = append(data, f.Data[s.Off:s.Off+int(s.Size)])
			dts = append(dts, d)
			stretch = append(stretch, m.refs[i].Stretch)
			d += int64(s.Dur)
		}
	}
	return
}

func checkData(t *testing.T, name string, got *mp4muxtest.Track, m *memTrack) {
	t.Helper()
	ss, data, _, _ := allSamples(m)
	if len(got.Samples) != len(ss) {
		t.Fatalf("%s: %d samples, want %d", name, len(got.Samples), len(ss))
	}
	for i, s := range got.Samples {
		if !bytes.Equal(s.Data, data[i]) {
			t.Fatalf("%s: sample %d bytes differ", name, i)
		}
		if s.Sync != ss[i].Sync {
			t.Fatalf("%s: sample %d sync = %v, want %v", name, i, s.Sync, ss[i].Sync)
		}
		if s.CTSOff < 0 {
			t.Fatalf("%s: sample %d has composition offset %d", name, i, s.CTSOff)
		}
	}
}

// presentation is the clock every track shares: sample i of m presents at
// O(stretch) + (dts+cts-MediaTime)/ts - A(stretch).
type presentation struct {
	anchor, origin map[int]float64
}

func newPresentation(tracks ...*memTrack) presentation {
	p := presentation{map[int]float64{}, map[int]float64{}}
	first := map[int]float64{}
	ends := map[int]float64{}
	for _, m := range tracks {
		ss, _, dts, st := allSamples(m)
		seen := map[int]bool{}
		for i, s := range ss {
			j := st[i]
			ts := float64(m.specAt(i, ss, st).Timescale)
			if !seen[j] {
				seen[j] = true
				pts := float64(dts[i]+s.CTS-m.specAt(i, ss, st).MediaTime) / ts
				if a, ok := first[j]; !ok || pts < a {
					first[j] = pts
				}
			}
			_ = ts
		}
		_ = ends
	}
	p.anchor = first
	// Ends: per track and stretch, first PTS plus the span of its samples.
	var stretches []int
	for j := range first {
		stretches = append(stretches, j)
	}
	sortInts(stretches)
	o := 0.0
	for _, j := range stretches {
		p.origin[j] = o
		next := o
		for _, m := range tracks {
			ss, _, dts, st := allSamples(m)
			var firstIdx, last = -1, -1
			for i := range ss {
				if st[i] == j {
					if firstIdx < 0 {
						firstIdx = i
					}
					last = i
				}
			}
			if firstIdx < 0 {
				continue
			}
			sp := m.specAt(firstIdx, ss, st)
			ts := float64(sp.Timescale)
			pts := float64(dts[firstIdx]+ss[firstIdx].CTS-sp.MediaTime) / ts
			span := float64(dts[last]+int64(ss[last].Dur)-dts[firstIdx]) / ts
			next = math.Max(next, o+pts-first[j]+span)
		}
		o = next
	}
	return p
}

func sortInts(a []int) {
	for i := range a {
		for j := i + 1; j < len(a); j++ {
			if a[j] < a[i] {
				a[i], a[j] = a[j], a[i]
			}
		}
	}
}

// specAt returns the spec in force at flattened sample index i.
func (m *memTrack) specAt(i int, ss []Sample, st []int) TrackSpec {
	spec := m.spec
	n := 0
	for k, f := range m.frags {
		if m.refs[k].Spec != nil {
			spec = *m.refs[k].Spec
		}
		n += len(f.Samples)
		if i < n {
			return spec
		}
	}
	return spec
}

// checkPTS compares the output's presentation times with the shared clock.
func checkPTS(t *testing.T, name string, got *mp4muxtest.Track, m *memTrack, p presentation, tol float64) {
	t.Helper()
	ss, _, dts, st := allSamples(m)
	for i, s := range ss {
		sp := m.specAt(i, ss, st)
		src := float64(dts[i]+s.CTS-sp.MediaTime)/float64(sp.Timescale) - p.anchor[st[i]] + p.origin[st[i]]
		if d := math.Abs(got.PTS(i) - src); d > tol {
			t.Fatalf("%s: sample %d presents at %.6f s, want %.6f (off by %.6f)", name, i, got.PTS(i), src, d)
		}
	}
}

func TestTiming(t *testing.T) {
	const vts, ats = 90000, 48000
	epoch := int64(1_700_000_000)
	bframes := func(base int64, n int, cts ...int64) Fragment {
		ss := samples(n, 3000, 20, 12)
		for i := range ss {
			ss[i].CTS = cts[i%len(cts)]
		}
		return frag(base, ss...)
	}
	tests := []struct {
		name  string
		video func() *memTrack
		audio func() *memTrack
		edits func(t *testing.T, v, a *mp4muxtest.Track)
	}{
		{
			name: "both start at zero",
			video: func() *memTrack {
				return (&memTrack{spec: vspec(vts, 160, 90, "a")}).add(0, frag(0, samples(24, 3000, 20, 12)...))
			},
			audio: func() *memTrack {
				return (&memTrack{spec: aspec(ats, 1, ats, "a")}).add(0, frag(0, samples(50, 1024, 10, 0)...))
			},
			edits: func(t *testing.T, v, a *mp4muxtest.Track) {
				if len(v.Edits)+len(a.Edits) != 0 {
					t.Errorf("edits %v %v, want none", v.Edits, a.Edits)
				}
				if v.HasCTTS || a.HasCTTS {
					t.Error("a track without composition offsets has a ctts")
				}
			},
		},
		{
			name: "video starts half a second after audio",
			video: func() *memTrack {
				return (&memTrack{spec: vspec(vts, 160, 90, "a")}).add(0, frag(45000, samples(24, 3000, 20, 12)...))
			},
			audio: func() *memTrack {
				return (&memTrack{spec: aspec(ats, 1, ats, "a")}).add(0, frag(0, samples(50, 1024, 10, 0)...))
			},
			edits: func(t *testing.T, v, a *mp4muxtest.Track) {
				if len(v.Edits) != 2 || v.Edits[0] != (mp4muxtest.Edit{Dur: 500, MediaTime: -1}) {
					t.Errorf("video edits %v, want an empty edit of 500 ms first", v.Edits)
				}
				if len(a.Edits) != 0 {
					t.Errorf("audio edits %v", a.Edits)
				}
			},
		},
		{
			name: "audio priming makes the video start later",
			video: func() *memTrack {
				return (&memTrack{spec: vspec(vts, 160, 90, "a")}).add(0, frag(0, samples(24, 3000, 20, 12)...))
			},
			audio: func() *memTrack {
				sp := aspec(ats, 1, ats, "a")
				sp.MediaTime = 1024
				return (&memTrack{spec: sp}).add(0, frag(0, samples(50, 1024, 10, 0)...))
			},
			edits: func(t *testing.T, v, a *mp4muxtest.Track) {
				if len(v.Edits) != 2 || v.Edits[0].MediaTime != -1 || v.Edits[0].Dur != 21 {
					t.Errorf("video edits %v, want a 21 ms empty edit", v.Edits)
				}
			},
		},
		{
			name: "composition offsets and an elst media time",
			video: func() *memTrack {
				sp := vspec(vts, 160, 90, "a")
				sp.MediaTime = 6000
				return (&memTrack{spec: sp}).add(0, bframes(0, 12, 6000, 12000, 6000, 9000))
			},
			audio: func() *memTrack {
				return (&memTrack{spec: aspec(ats, 1, ats, "a")}).add(0, frag(0, samples(30, 1024, 10, 0)...))
			},
			edits: func(t *testing.T, v, a *mp4muxtest.Track) {
				if len(v.Edits) != 1 || v.Edits[0].MediaTime != 6000 {
					t.Errorf("video edits %v, want one media edit starting at 6000", v.Edits)
				}
				if !v.HasCTTS || a.HasCTTS {
					t.Errorf("ctts: video %v, audio %v", v.HasCTTS, a.HasCTTS)
				}
			},
		},
		{
			name: "negative composition offsets are shifted to zero",
			video: func() *memTrack {
				return (&memTrack{spec: vspec(vts, 160, 90, "a")}).add(0, bframes(0, 12, 0, 6000, -3000, -6000))
			},
			audio: func() *memTrack {
				return (&memTrack{spec: aspec(ats, 1, ats, "a")}).add(0, frag(0, samples(30, 1024, 10, 0)...))
			},
			edits: func(t *testing.T, v, a *mp4muxtest.Track) {
				if v.CTTSVersion != 0 {
					t.Errorf("ctts version %d", v.CTTSVersion)
				}
				if len(v.Edits) != 1 || v.Edits[0].MediaTime != 6000 {
					t.Errorf("video edits %v, want media_time 6000 (the shift)", v.Edits)
				}
			},
		},
		{
			name: "epoch-based decode times",
			video: func() *memTrack {
				return (&memTrack{spec: vspec(vts, 160, 90, "a")}).add(0, frag(epoch*vts, samples(24, 3000, 20, 12)...))
			},
			audio: func() *memTrack {
				return (&memTrack{spec: aspec(ats, 1, ats, "a")}).add(0, frag(epoch*ats+4800, samples(50, 1024, 10, 0)...))
			},
			edits: func(t *testing.T, v, a *mp4muxtest.Track) {},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, a := tc.video(), tc.audio()
			f, _ := muxMem(t, v, a)
			checkData(t, "video", f.Tracks[0], v)
			checkData(t, "audio", f.Tracks[1], a)
			p := newPresentation(v, a)
			// Delays are rounded to the movie timescale (1 ms).
			checkPTS(t, "video", f.Tracks[0], v, p, 0.0006)
			checkPTS(t, "audio", f.Tracks[1], a, p, 0.0006)
			tc.edits(t, f.Tracks[0], f.Tracks[1])
		})
	}
}

// The fixtures' video ends at 2.000 s and audio at 2.021 s. Joined with a
// second copy, the second stretch must start where the longer track ended,
// shortening nothing and drifting nothing.
func TestPeriodJoinAVMismatch(t *testing.T) {
	twice := func(ft fixtureTrack) Track {
		init, segs := fixtureSegments(t, ft)
		var fs []FMP4Segment
		for _, st := range []int{0, 1} {
			for _, s := range segs {
				fs = append(fs, FMP4Segment{Stretch: st, Load: bytesLoader(s)})
			}
		}
		return singleTrack(t, init, fs)
	}
	vt, at := twice(fixtureTracks[0]), twice(fixtureTracks[1])
	data, _ := mux(t, vt, at)
	f := readOut(t, data)
	v, a := f.Tracks[0], f.Tracks[1]
	if len(v.Samples) != 96 || len(a.Samples) != 190 {
		t.Fatalf("%d video, %d audio samples", len(v.Samples), len(a.Samples))
	}
	audioEnd := 97024.0 / 48000
	// The second stretch starts at the audio's end for both tracks.
	if got := v.PTS(48); math.Abs(got-audioEnd) > 1.0/12288 {
		t.Errorf("video stretch 2 starts at %.6f, want %.6f", got, audioEnd)
	}
	if got := a.PTS(95); math.Abs(got-audioEnd) > 1.0/48000 {
		t.Errorf("audio stretch 2 starts at %.6f, want %.6f", got, audioEnd)
	}
	// The video's last delta absorbed the difference.
	last := v.Samples[47]
	if want := int64(512 + math.Round((audioEnd-2.0)*12288)); last.Dur != want {
		t.Errorf("video sample 47 lasts %d ticks, want %d", last.Dur, want)
	}
	if got, want := float64(v.MdhdDuration)/12288, audioEnd+2.0; math.Abs(got-want) > 1.0/12288 {
		t.Errorf("video duration %.6f, want %.6f", got, want)
	}
	if got, want := float64(a.MdhdDuration)/48000, 2*audioEnd; math.Abs(got-want) > 1.0/48000 {
		t.Errorf("audio duration %.6f, want %.6f", got, want)
	}
	if d := f.MovieDuration; math.Abs(float64(d)/1000-2*audioEnd) > 0.002 {
		t.Errorf("movie duration %d ms", d)
	}
	// No drift: the same sample of each stretch is exactly one stretch apart.
	for i := range 48 {
		d := v.PTS(48+i) - v.PTS(i)
		if math.Abs(d-audioEnd) > 1.0/12288 {
			t.Fatalf("video sample %d moved %.6f s between stretches, want %.6f", i, d, audioEnd)
		}
	}
	for i := range 95 {
		d := a.PTS(95+i) - a.PTS(i)
		if math.Abs(d-audioEnd) > 1.0/48000 {
			t.Fatalf("audio sample %d moved %.6f s between stretches, want %.6f", i, d, audioEnd)
		}
	}
	if ffmpegPath() != "" {
		checkFFmpeg(t, data)
	}
}

func TestHoleInsideStretch(t *testing.T) {
	// 0.1 s missing between the second and third audio segments.
	a := (&memTrack{spec: aspec(48000, 1, 48000, "a")}).
		add(0, frag(0, samples(10, 1024, 10, 0)...)).
		add(0, frag(10*1024, samples(10, 1024, 10, 0)...)).
		add(0, frag(20*1024+4800, samples(10, 1024, 10, 0)...))
	v := (&memTrack{spec: vspec(90000, 16, 16, "a")}).add(0, frag(0, samples(24, 3750, 10, 12)...))
	f, _ := muxMem(t, v, a)
	checkData(t, "audio", f.Tracks[1], a)
	if got := f.Tracks[1].Samples[19].Dur; got != 1024+4800 {
		t.Errorf("sample before the hole lasts %d ticks, want %d", got, 1024+4800)
	}
	if got := f.Tracks[1].Samples[18].Dur; got != 1024 {
		t.Errorf("sample 18 lasts %d ticks", got)
	}
	checkPTS(t, "audio", f.Tracks[1], a, newPresentation(v, a), 0.0006)
}

func TestTimelineRegression(t *testing.T) {
	mk := func(secondBase int64) *memTrack {
		return (&memTrack{spec: aspec(48000, 1, 48000, "a")}).
			add(0, frag(0, samples(10, 1000, 4, 0)...)).
			add(0, frag(secondBase, samples(10, 1000, 4, 0)...))
	}
	tests := []struct {
		name string
		base int64
		code string
	}{
		{"exact", 10000, ""},
		{"overlap of half a sample", 9500, ""},
		{"overlap of a whole sample", 9000, ""},
		{"overlap of more than a sample", 8999, CodeTimelineRegression},
		{"overlap of several samples", 5000, CodeTimelineRegression},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Plan(context.Background(), []Track{mk(tc.base)})
			var me *Error
			switch {
			case tc.code == "" && err != nil:
				t.Fatalf("Plan: %v", err)
			case tc.code != "" && (!errors.As(err, &me) || me.Code != tc.code):
				t.Fatalf("Plan error %v, want code %s", err, tc.code)
			}
		})
	}
	// An overlap shortens the sample before it.
	f, _ := muxMem(t, mk(9500))
	if got := f.Tracks[0].Samples[9].Dur; got != 500 {
		t.Errorf("last sample before an overlap lasts %d, want 500", got)
	}
}

func TestSecondStretchJoinsTheFirst(t *testing.T) {
	// The second stretch of the only track cannot start before the first
	// one's start, however the clocks line up; with equal clocks it joins.
	m := (&memTrack{spec: aspec(48000, 1, 48000, "a")}).
		add(0, frag(0, samples(10, 1000, 4, 0)...)).
		add(1, frag(0, samples(10, 1000, 4, 0)...))
	f, _ := muxMem(t, m)
	if got := f.Tracks[0].Samples[10].DTS; got != 10000 {
		t.Errorf("second stretch starts at %d, want 10000", got)
	}
}

func TestTimescaleChange(t *testing.T) {
	sp90 := vspec(90000, 160, 90, "cfg")
	sp12 := vspec(12288, 160, 90, "cfg")
	epoch := int64(1_700_000_000)
	// Stretch 0 at 90000 ticks/s, stretch 1 at 12288 with an epoch-based
	// tfdt: base*90000 would overflow int64 if it were multiplied.
	m := (&memTrack{spec: sp90}).
		add(0, frag(0, samples(30, 3000, 10, 10)...)).
		addSpec(1, sp12, frag(epoch*12288, samples(1000, 410, 10, 10)...))
	f, _ := muxMem(t, m)
	tr := f.Tracks[0]
	if tr.Timescale != 90000 {
		t.Fatalf("timescale %d, want the first stretch's 90000", tr.Timescale)
	}
	checkData(t, "video", tr, m)
	// Stretch 1 starts where stretch 0 ended (1 s), and every position is
	// the exact rescale of its source position, so rounding does not
	// accumulate: 1000 samples of 410/12288 s is 410*1000*90000/12288 ticks.
	start := tr.Samples[30].DTS
	if start != 90000 {
		t.Errorf("stretch 1 starts at %d, want 90000", start)
	}
	for i := 0; i <= 1000; i++ {
		var got int64
		if i == 1000 {
			got = int64(tr.MdhdDuration) - start
		} else {
			got = tr.Samples[30+i].DTS - start
		}
		want := int64(math.Round(float64(i) * 410 * 90000 / 12288))
		if got != want {
			t.Fatalf("sample %d at +%d ticks, want %d", i, got, want)
		}
	}
	naive := int64(1000 * 410 * 90000 / 12288)
	if int64(tr.MdhdDuration)-start == naive {
		t.Logf("note: carried total equals the truncating total (%d)", naive)
	}
}

// A new init inside a stretch may not change the timescale or the edit
// list: the stretch's samples share one clock. It is a codec parameter
// change the export can name, not malformed media. A segment counts as
// inside a stretch when an earlier segment of the stretch exists, with or
// without samples.
func TestTimescaleChangeInsideAStretchIsCodecParamsDiffer(t *testing.T) {
	base := vspec(90000, 160, 90, "cfg")
	edited := base
	edited.MediaTime = 3000
	tests := []struct {
		name  string
		later TrackSpec
		empty bool
	}{
		{"timescale", vspec(12288, 160, 90, "cfg"), false},
		{"media time", edited, false},
		{"timescale after a segment without samples", vspec(12288, 160, 90, "cfg"), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := &memTrack{spec: base}
			if tc.empty {
				m.add(0, frag(0))
			} else {
				m.add(0, frag(0, samples(4, 3000, 4, 0)...))
			}
			m.addSpec(0, tc.later, frag(12000, samples(4, 3000, 4, 0)...))
			_, err := Plan(context.Background(), []Track{m})
			var me *Error
			if !errors.As(err, &me) || me.Code != CodeCodecParamsDiffer {
				t.Fatalf("Plan error %v, want code %s", err, CodeCodecParamsDiffer)
			}
		})
	}
}

func TestCodecParamsDiffer(t *testing.T) {
	base := vspec(90000, 160, 90, "cfg")
	withBtrt := func(sp TrackSpec, rate byte) TrackSpec {
		e := sampleEntry("avc1", visualFixedBytes(160, 90), rawBox("avcC", "cfg"), rawBox("btrt", string([]byte{0, 0, 0, rate})))
		sp.Stsd = stsdOf(e)
		return sp
	}
	twoEntries := base
	twoEntries.Stsd = stsdOf(sampleEntry("avc1", visualFixedBytes(160, 90), rawBox("avcC", "cfg")), sampleEntry("avc1", visualFixedBytes(160, 90), rawBox("avcC", "cfg")))
	hevc := base
	hevc.Stsd = stsdOf(sampleEntry("hvc1", visualFixedBytes(160, 90), rawBox("hvcC", "cfg")))
	audioBase := aspec(48000, 2, 48000, "esds-1")
	tests := []struct {
		name         string
		first, later TrackSpec
		bad          bool
	}{
		{"identical", base, base, false},
		{"a different timescale alone", base, vspec(12288, 160, 90, "cfg"), false},
		{"a different btrt", withBtrt(base, 1), withBtrt(base, 2), false},
		{"a different fourcc", base, hevc, true},
		{"a different avcC", base, vspec(90000, 160, 90, "other"), true},
		{"different dimensions", base, vspec(90000, 320, 180, "cfg"), true},
		{"a different entry count", base, twoEntries, true},
		{"a different esds", audioBase, aspec(48000, 2, 48000, "esds-2"), true},
		{"a different channel count", audioBase, aspec(48000, 1, 48000, "esds-1"), true},
		{"a different sample rate", audioBase, aspec(44100, 2, 44100, "esds-1"), true},
		{"a different handler", base, audioBase, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := (&memTrack{spec: tc.first}).
				add(0, frag(0, samples(4, 1000, 4, 0)...)).
				addSpec(1, tc.later, frag(0, samples(4, 1000, 4, 0)...))
			_, err := Plan(context.Background(), []Track{m})
			var me *Error
			switch {
			case tc.bad && (!errors.As(err, &me) || me.Code != CodeCodecParamsDiffer):
				t.Fatalf("Plan error %v, want code %s", err, CodeCodecParamsDiffer)
			case !tc.bad && err != nil:
				t.Fatalf("Plan: %v", err)
			}
		})
	}
}

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func rawBox(typ, body string) []byte {
	return append(be32(uint32(8+len(body))), append([]byte(typ), body...)...)
}

func TestChunks(t *testing.T) {
	// One 2.5 s segment is cut at 1 s; the next segment starts a new chunk
	// even though the previous one is short; a description change cuts too.
	sp := vspec(1000, 16, 16, "a")
	sp.Stsd = stsdOf(sampleEntry("avc1", visualFixedBytes(16, 16), rawBox("avcC", "a")), sampleEntry("avc1", visualFixedBytes(16, 16), rawBox("avcC", "a")))
	long := samples(25, 100, 10, 5) // 2.5 s
	third := samples(6, 100, 10, 5)
	for i := 3; i < 6; i++ {
		third[i].Desc = 2
	}
	m := (&memTrack{spec: sp}).
		add(0, frag(0, long...)).
		add(0, frag(2500, samples(3, 100, 10, 5)...)).
		add(0, frag(2800, third...))
	f, _ := muxMem(t, m)
	tr := f.Tracks[0]
	wantFirst := []int{0, 10, 20, 25, 28, 31}
	if len(tr.ChunkFirst) != len(wantFirst) {
		t.Fatalf("chunks start at %v, want %v", tr.ChunkFirst, wantFirst)
	}
	for i, w := range wantFirst {
		if tr.ChunkFirst[i] != w {
			t.Fatalf("chunks start at %v, want %v", tr.ChunkFirst, wantFirst)
		}
	}
	if tr.MaxChunkTicks > 1000 {
		t.Errorf("a chunk spans %d ticks, more than 1 s", tr.MaxChunkTicks)
	}
	for i := 31; i < 34; i++ {
		if tr.SampleDescIdx[i] != 2 {
			t.Errorf("sample %d uses description %d, want 2", i, tr.SampleDescIdx[i])
		}
	}
	if tr.SampleDescIdx[30] != 1 {
		t.Errorf("sample 30 uses description %d", tr.SampleDescIdx[30])
	}
}

func TestInterleaveAndHeaders(t *testing.T) {
	var tracks []Track
	var mems []*memTrack
	for _, ft := range fixtureTracks {
		tracks = append(tracks, fixtureTrackOf(t, ft, nil))
	}
	_ = mems
	data, _ := mux(t, tracks...)
	f := readOut(t, data)

	// Chunk order in the file follows time.
	type ck struct {
		off  int64
		time float64
	}
	var cks []ck
	for _, tr := range f.Tracks {
		for _, first := range tr.ChunkFirst {
			cks = append(cks, ck{tr.Samples[first].Off, float64(tr.Samples[first].DTS) / float64(tr.Timescale)})
		}
	}
	sortBy(cks, func(a, b ck) bool { return a.off < b.off })
	for i := 1; i < len(cks); i++ {
		if cks[i].time < cks[i-1].time-1e-9 {
			t.Fatalf("chunk at offset %d (t=%.3f) follows chunk at t=%.3f", cks[i].off, cks[i].time, cks[i-1].time)
		}
	}
	for _, tr := range f.Tracks {
		if tr.MaxChunkTicks > int64(tr.Timescale) {
			t.Errorf("%s chunk of %d ticks exceeds 1 s", tr.Handler, tr.MaxChunkTicks)
		}
	}
	if f.Tracks[0].Chunks != 4 || f.Tracks[1].Chunks != 5 {
		t.Errorf("chunks %d and %d, want one per segment (4 and 5)", f.Tracks[0].Chunks, f.Tracks[1].Chunks)
	}

	if f.Major != "isom" {
		t.Errorf("major brand %q", f.Major)
	}
	for _, b := range []string{"isom", "iso2", "avc1"} {
		if !contains(f.Brands, b) {
			t.Errorf("brands %v lack %s", f.Brands, b)
		}
	}
	for _, b := range []string{"cenc", "cbcs", "iso5", "iso6", "dash"} {
		if contains(f.Brands, b) {
			t.Errorf("brands %v contain %s", f.Brands, b)
		}
	}
	if f.Boxes[0] != "ftyp" || f.Boxes[1] != "moov" || f.Boxes[2] != "mdat" || len(f.Boxes) != 3 {
		t.Errorf("top-level boxes %v, want ftyp moov mdat", f.Boxes)
	}
	if f.Tracks[0].ID != 1 || f.Tracks[1].ID != 2 || f.Tracks[0].AltGroup != 0 || f.Tracks[1].AltGroup != 1 {
		t.Errorf("track IDs %d,%d alternate groups %d,%d", f.Tracks[0].ID, f.Tracks[1].ID, f.Tracks[0].AltGroup, f.Tracks[1].AltGroup)
	}
	if f.Tracks[0].Width != 160 || f.Tracks[0].Height != 90 || !f.Tracks[0].HasSTSS {
		t.Errorf("video %dx%d stss=%v", f.Tracks[0].Width, f.Tracks[0].Height, f.Tracks[0].HasSTSS)
	}
	if f.Tracks[1].HasSTSS {
		t.Error("audio has an stss")
	}
	if f.MdatHeader != 8 || f.MdatEnd != f.Size {
		t.Errorf("mdat header %d, ends at %d of %d", f.MdatHeader, f.MdatEnd, f.Size)
	}
}

// A track whose init says track 2 gets output ID 1 when it is alone.
func TestTrackIDsAreRenumbered(t *testing.T) {
	data, _ := mux(t, fixtureTrackOf(t, fixtureTracks[1], nil))
	f := readOut(t, data)
	if len(f.Tracks) != 1 || f.Tracks[0].ID != 1 {
		t.Fatalf("tracks %+v", f.Tracks)
	}
}

func sortBy[T any](s []T, less func(a, b T) bool) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && less(s[j], s[j-1]); j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// Every failure Plan returns says which kind it is: media it cannot mux
// (ErrMalformed, or an *Error with a stable code), or a bug in what it was
// given (ErrInternal). Export reports the two differently, and neither as a
// disk error.
func TestPlanRejects(t *testing.T) {
	good := vspec(90000, 16, 16, "a")
	tests := []struct {
		name   string
		tracks []Track
		want   error
	}{
		{"no tracks", nil, ErrInternal},
		{"no samples", []Track{&memTrack{spec: good}}, ErrMalformed},
		{"zero timescale", []Track{(&memTrack{spec: vspec(0, 16, 16, "a")}).add(0, frag(0, samples(1, 1, 1, 0)...))}, ErrInternal},
		{"bad stsd", []Track{(&memTrack{spec: TrackSpec{Handler: "vide", Timescale: 1, Stsd: []byte("nope")}}).add(0, frag(0, samples(1, 1, 1, 0)...))}, ErrMalformed},
		{"description out of range", []Track{(&memTrack{spec: good}).add(0, frag(0, Sample{Size: 1, Dur: 1, Sync: true, Desc: 2}))}, ErrMalformed},
		{"stretch goes backwards", []Track{(&memTrack{spec: good}).add(1, frag(0, samples(1, 1, 1, 0)...)).add(0, frag(1, samples(1, 1, 1, 0)...))}, ErrInternal},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Plan(context.Background(), tc.tracks)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Plan = %v, want %v", err, tc.want)
			}
		})
	}
}

// Every error mp4mux makes is of a kind a caller can tell apart: none is a
// bare fmt.Errorf or errors.New that only wraps nothing. A wrapped cause
// (%w) keeps the kind of what it wraps.
func TestEveryErrorHasAKind(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	bare := regexp.MustCompile(`fmt\.Errorf\("[^"]*"`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, m := range bare.FindAllString(line, -1) {
				if !strings.Contains(m, "%w") {
					t.Errorf("%s:%d: %s returns an error of no kind", f, i+1, strings.TrimSpace(line))
				}
			}
		}
	}
}

func TestCancellation(t *testing.T) {
	m := (&memTrack{spec: aspec(48000, 1, 48000, "a")}).add(0, frag(0, samples(10, 1000, 4, 0)...))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Plan(ctx, []Track{m}); !errors.Is(err, context.Canceled) {
		t.Errorf("Plan with a cancelled context: %v", err)
	}
	l, err := Plan(context.Background(), []Track{m})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := l.WriteTo(ctx, &buf, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("WriteTo with a cancelled context: %v", err)
	}
}

// Cancelling in the middle of WriteTo stops before the next chunk.
func TestCancelDuringWrite(t *testing.T) {
	m := &memTrack{spec: aspec(48000, 1, 48000, "a")}
	for i := range 5 {
		m.add(0, frag(int64(i)*4000, samples(4, 1000, 4, 0)...))
	}
	l, err := Plan(context.Background(), []Track{m})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, err = l.WriteTo(ctx, &bytes.Buffer{}, func(done, total int64) {
		calls++
		if calls == 2 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || calls != 2 {
		t.Errorf("err %v after %d chunks, want cancellation after 2", err, calls)
	}
}

func TestProgress(t *testing.T) {
	m := &memTrack{spec: aspec(48000, 1, 48000, "a")}
	for i := range 5 {
		m.add(0, frag(int64(i)*4000, samples(4, 1000, 4, 0)...))
	}
	l, err := Plan(context.Background(), []Track{m})
	if err != nil {
		t.Fatal(err)
	}
	var last, calls int64
	_, err = l.WriteTo(context.Background(), &bytes.Buffer{}, func(done, total int64) {
		calls++
		if total != l.Size() || done < last || done > total {
			t.Errorf("progress %d/%d after %d", done, total, last)
		}
		last = done
	})
	if err != nil || calls != 5 || last != l.Size() {
		t.Errorf("err %v, %d calls, last %d of %d", err, calls, last, l.Size())
	}
}

// A source that changes between the passes is an error, not a corrupt file.
func TestSourceChangedBetweenPasses(t *testing.T) {
	m := (&memTrack{spec: aspec(48000, 1, 48000, "a")}).add(0, frag(0, samples(4, 1000, 4, 0)...))
	l, err := Plan(context.Background(), []Track{m})
	if err != nil {
		t.Fatal(err)
	}
	// Same total size, so only a per-sample check can notice.
	m.frags[0].Samples[1].Size = 3
	m.frags[0].Samples[2].Size = 5
	if _, err := l.WriteTo(context.Background(), &bytes.Buffer{}, nil); err == nil {
		t.Fatal("WriteTo succeeded")
	}
}

func TestMulDiv(t *testing.T) {
	tests := []struct {
		a    int64
		b, c uint64
		want int64
		ok   bool
	}{
		{10, 3, 4, 8, true},   // 7.5 rounds away from zero
		{-10, 3, 4, -8, true}, // -7.5
		{7, 1, 3, 2, true},
		{1_700_000_000 * 90000, 90000, 48000, 286_875_000_000_000, true},
		{4_000_000_000_000_000_000, 90000, 48000, 7_500_000_000_000_000_000, true}, // the product needs 79 bits
		{math.MaxInt64, 2, 1, 0, false},
		{1, 1, 0, 0, false},
		{math.MinInt64 / 2, 1, 1, math.MinInt64 / 2, true},
	}
	for _, tc := range tests {
		got, ok := mulDiv(tc.a, tc.b, tc.c)
		if ok != tc.ok || ok && got != tc.want {
			t.Errorf("mulDiv(%d, %d, %d) = %d, %v; want %d, %v", tc.a, tc.b, tc.c, got, ok, tc.want, tc.ok)
		}
	}
}
