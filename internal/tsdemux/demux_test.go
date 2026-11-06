package tsdemux

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
)

const fixtures = "../../testdata/ts"

func readSeg(t testing.TB, dir string, n int, pattern string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtures, dir, fmt.Sprintf(pattern, n)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// stream is every sample of one stream of a fixture, with times in seconds.
type stream struct {
	spec    *mp4mux.TrackSpec
	codec   string
	samples [][]byte
	pts     []float64
	dts     []float64
	dur     []float64
}

// demuxAll demuxes the segments of a fixture in order the way an export
// does: the first one fixes the reference, the others are placed near it by
// their nominal start (half a second apiece).
func demuxAll(t testing.TB, dir, pattern string, n int, o Options) (v, a *stream) {
	t.Helper()
	var anchor int64
	for i := range n {
		oo := o
		oo.Payload = true
		if i > 0 {
			oo.HasRef, oo.Ref = true, anchor+int64(i)*ClockRate/2
		}
		r, err := Demux(readSeg(t, dir, i, pattern), oo)
		if err != nil {
			t.Fatalf("segment %d: %v", i, err)
		}
		if r.SampleAES {
			t.Fatal("sample aes")
		}
		if i == 0 {
			anchor = r.Anchor
		}
		add := func(dst **stream, tr *Track) {
			if tr == nil {
				return
			}
			if *dst == nil {
				*dst = &stream{codec: tr.Codec}
			}
			s := *dst
			if tr.Spec != nil && s.spec == nil {
				s.spec = tr.Spec
			}
			ts := float64(ClockRate)
			if tr.Kind == "soun" {
				ts = float64(tr.Spec.Timescale)
			}
			dts := tr.Frag.BaseDTS
			for _, sm := range tr.Frag.Samples {
				s.samples = append(s.samples, tr.Frag.Data[sm.Off:sm.Off+int(sm.Size)])
				s.dts = append(s.dts, float64(dts)/ts)
				s.pts = append(s.pts, float64(dts+sm.CTS)/ts)
				s.dur = append(s.dur, float64(sm.Dur)/ts)
				dts += int64(sm.Dur)
			}
		}
		add(&v, r.Video)
		add(&a, r.Audio)
	}
	return v, a
}

// dropParamNALs removes parameter sets and delimiters from a length-prefixed
// access unit, as the reference and the export differ in where they keep them.
func dropParamNALs(au []byte, hevc bool) []byte {
	var out []byte
	for len(au) >= 4 {
		n := int(binary.BigEndian.Uint32(au))
		nal := au[4 : 4+n]
		au = au[4+n:]
		typ := int(nal[0] & 0x1F)
		drop := typ == 7 || typ == 8 || typ == 9
		if hevc {
			typ = int(nal[0] >> 1 & 0x3F)
			drop = typ >= 32 && typ <= 35
		}
		if !drop {
			out = append(out, nal...)
			out = append(out, 0xFF, 0xFE) // separator, so splits stay distinct
		}
	}
	return out
}

func refTracks(t testing.TB, dir string) (v, a *mp4muxtest.Track) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtures, dir, "ref.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := mp4muxtest.Read(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range f.Tracks {
		switch tr.Handler {
		case "vide":
			v = tr
		case "soun":
			if a == nil {
				a = tr
			}
		}
	}
	return v, a
}

func TestDemuxMatchesReference(t *testing.T) {
	cases := []struct {
		dir, pattern string
		segs         int
		hevc         bool
		vcodec       string
		acodec       string
	}{
		{"h264_aac", "seg-%d.ts", 4, false, CodecH264, CodecAAC},
		{"hevc_aac", "seg-%d.ts", 4, true, CodecH265, CodecAAC},
		{"h264_mp3", "seg-%d.ts", 4, false, CodecH264, CodecMP3},
		{"h264_ac3", "seg-%d.ts", 4, false, CodecH264, CodecAC3},
		{"h264_eac3", "seg-%d.ts", 4, false, CodecH264, CodecEAC3},
		{"wrap", "seg-%d.ts", 4, false, CodecH264, CodecAAC},
	}
	for _, c := range cases {
		t.Run(c.dir, func(t *testing.T) {
			v, a := demuxAll(t, c.dir, c.pattern, c.segs, Options{Video: true, Audio: true})
			rv, ra := refTracks(t, c.dir)
			if v == nil || a == nil || v.codec != c.vcodec || a.codec != c.acodec {
				t.Fatalf("streams = %v %v", v != nil, a != nil)
			}
			if len(v.samples) != len(rv.Samples) {
				t.Fatalf("video samples = %d, reference %d", len(v.samples), len(rv.Samples))
			}
			sync := 0
			for i := range v.samples {
				want := dropParamNALs(rv.Samples[i].Data, c.hevc)
				got := dropParamNALs(v.samples[i], c.hevc)
				if !bytes.Equal(got, want) {
					t.Fatalf("video sample %d differs: %d bytes, want %d", i, len(got), len(want))
				}
				if d := (v.pts[i] - v.pts[0]) - (rv.PTS(i) - rv.PTS(0)); math.Abs(d) > 1.0/ClockRate {
					t.Errorf("video pts %d off by %v", i, d)
				}
				if rv.Samples[i].Sync {
					sync++
				}
			}
			if sync == 0 {
				t.Fatal("reference has no sync samples")
			}
			if len(a.samples) != len(ra.Samples) {
				t.Fatalf("audio samples = %d, reference %d", len(a.samples), len(ra.Samples))
			}
			for i := range a.samples {
				if !bytes.Equal(a.samples[i], ra.Samples[i].Data) {
					t.Fatalf("audio sample %d differs: %d bytes, want %d", i, len(a.samples[i]), len(ra.Samples[i].Data))
				}
				// Audio is timed by its sample count; the reference by 90 kHz
				// timestamps rescaled, so they may differ by a tick or so.
				if d := (a.pts[i] - a.pts[0]) - (ra.PTS(i) - ra.PTS(0)); math.Abs(d) > 2.0/float64(a.spec.Timescale) {
					t.Errorf("audio pts %d off by %v", i, d)
				}
			}
			if v.spec == nil || a.spec == nil {
				t.Fatal("no sample entries")
			}
		})
	}
}

// A PES that starts a frame or more away from where the previous one ended
// moves the timeline (the last frame absorbs the gap or the overlap); one
// that is a tick off does not.
func TestAudioGapsMoveTheTimeline(t *testing.T) {
	newAC := func() *audioCollector {
		a := &audioCollector{c: &clock{}, o: Options{}, rate: 48000}
		a.c.set, a.c.ref = true, 0
		return a
	}
	a := newAC()
	a.place(0)
	for range 2 {
		a.push(nil, 1024)
	}
	a.place(2048*ClockRate/48000 + 1) // a tick off: ignored
	a.push(nil, 1024)
	if a.durs[1] != 1024 {
		t.Fatalf("jitter changed a duration to %d", a.durs[1])
	}
	a.place(5120 * ClockRate / 48000) // one frame later than the end at 3072
	if a.durs[2] != 1024+2048 {
		t.Fatalf("a gap of 2048 ticks left the last duration at %d", a.durs[2])
	}
	a.push(nil, 1024)
	a.place(4096 * ClockRate / 48000) // overlaps by 2048
	if a.durs[3] != 0 {
		t.Fatalf("an overlap longer than the frame left the last duration at %d", a.durs[3])
	}
}

// retype rewrites the stream type of the PMT entries of type from, and the CRC.
func retype(t testing.TB, b []byte, from, to byte) []byte {
	t.Helper()
	b = append([]byte(nil), b...)
	for off := 0; off+188 <= len(b); off += 188 {
		p := b[off : off+188]
		if int(p[1]&0x1F)<<8|int(p[2]) != 0x1000 || p[1]&0x40 == 0 {
			continue
		}
		sec := p[5:]
		end := 3 + (int(sec[1]&0x0F)<<8 | int(sec[2]))
		for j := 12 + (int(sec[10]&0x0F)<<8 | int(sec[11])); j < end-4; j += 5 + (int(sec[j+3]&0x0F)<<8 | int(sec[j+4])) {
			if sec[j] == from {
				sec[j] = to
			}
		}
		binary.BigEndian.PutUint32(sec[end-4:], crc32MPEG(sec[:end-4]))
	}
	return b
}

// Each encrypted stream type alone makes the segment SAMPLE-AES; the types of
// an unsupported codec name it.
func TestPMTClassification(t *testing.T) {
	for _, c := range []struct {
		dir, pattern string
		from, to     byte
		aes          bool
		unsupported  string
	}{
		{"h264_aac", "seg-%d.ts", 0x1B, 0xDB, true, ""},
		{"h264_aac", "seg-%d.ts", 0x0F, 0xCF, true, ""},
		{"h264_ac3", "seg-%d.ts", 0x81, 0xC1, true, ""},
		{"h264_eac3", "seg-%d.ts", 0x87, 0xC2, true, ""},
		{"h264_aac", "seg-%d.ts", 0x0F, 0x11, false, "aac-latm"},
		{"h264_aac", "seg-%d.ts", 0x0F, 0x82, false, "dts"},
		{"h264_aac", "seg-%d.ts", 0x1B, 0x02, false, "mpeg2video"},
	} {
		t.Run(fmt.Sprintf("%#x-%#x", c.from, c.to), func(t *testing.T) {
			r, err := Demux(retype(t, readSeg(t, c.dir, 0, c.pattern), c.from, c.to), Options{Video: true, Audio: true})
			if err != nil {
				t.Fatal(err)
			}
			if r.SampleAES != c.aes {
				t.Fatalf("SampleAES = %v", r.SampleAES)
			}
			var ue *UnsupportedError
			err = r.VideoErr
			if c.to == 0x11 || c.to == 0x82 {
				err = r.AudioErr
			}
			if c.unsupported != "" && (!errors.As(err, &ue) || ue.Name != c.unsupported) {
				t.Fatalf("error = %v, want unsupported %q", err, c.unsupported)
			}
			if c.aes && (r.Video != nil || r.Audio != nil) {
				t.Fatal("encrypted samples were returned")
			}
		})
	}
}

// An E-AC-3 access unit is an independent substream and the dependent
// substreams after it: one sample, and the dec3 box counts the dependents.
func TestEAC3DependentSubstreamsJoinTheirAccessUnit(t *testing.T) {
	frame := func(strmtyp, substream uint32, words int) []byte {
		var w bitWriter
		w.put(0x0B77, 16)
		w.put(strmtyp, 2)
		w.put(substream, 3)
		w.put(uint32(words-1), 11)
		w.put(0, 2) // fscod: 48 kHz
		w.put(3, 2) // numblkscod: 6 blocks
		w.put(7, 3) // acmod: 3/2
		w.put(1, 1) // lfeon
		w.put(16, 5)
		out := make([]byte, words*2)
		copy(out, w.b)
		return out
	}
	pes := append(append(frame(0, 0, 96), frame(1, 0, 40)...), append(frame(0, 0, 96), frame(1, 0, 40)...)...)
	a := &audioCollector{c: &clock{}, o: Options{Payload: true}}
	a.c.set = true
	if err := a.addEAC3(0, pes); err != nil {
		t.Fatal(err)
	}
	if len(a.sizes) != 2 || a.sizes[0] != 192+80 || a.durs[0] != 1536 {
		t.Fatalf("access units: sizes %v durations %v", a.sizes, a.durs)
	}
	if a.ec3.deps != 1 {
		t.Fatalf("dependent substreams = %d, want 1", a.ec3.deps)
	}
	dec3 := boxNamed(a.stsd, "dec3")
	// num_dep_sub is the four bits before chan_loc in the substream's last bytes.
	if dec3 == nil || dec3[len(dec3)-2]&0x1E>>1 != 1 {
		t.Fatalf("dec3 = %x", dec3)
	}
}
