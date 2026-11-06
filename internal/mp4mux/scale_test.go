package mp4mux

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"runtime"
	"testing"

	mp4 "github.com/abema/go-mp4"
)

// genTrack is a Track that makes its segments up on demand, so a test can
// mux hours of media or gigabytes without holding them.
type genTrack struct {
	spec    TrackSpec
	segs    int
	perSeg  int
	dur     uint32
	size    uint32 // bytes per sample
	lastLow uint32 // bytes taken off the last sample
	gop     int
	cts     []int64
	buf     []byte
}

func (g *genTrack) Spec() TrackSpec { return g.spec }

func (g *genTrack) Segments() []SegmentRef { return make([]SegmentRef, g.segs) }

func (g *genTrack) Read(_ context.Context, i int, payload bool) (Fragment, error) {
	f := Fragment{BaseDTS: int64(i) * int64(g.perSeg) * int64(g.dur)}
	f.Samples = make([]Sample, g.perSeg)
	for k := range f.Samples {
		size := g.size
		if i == g.segs-1 && k == g.perSeg-1 {
			size -= g.lastLow
		}
		s := Sample{Size: size, Dur: g.dur, Desc: 1, Sync: g.gop == 0 || k%g.gop == 0, Off: k * int(g.size)}
		if len(g.cts) > 0 {
			s.CTS = g.cts[k%len(g.cts)]
		}
		f.Samples[k] = s
	}
	if payload {
		f.Data = g.buf
	}
	return f, nil
}

func newGen(spec TrackSpec, segs, perSeg int, dur, size uint32) *genTrack {
	return &genTrack{spec: spec, segs: segs, perSeg: perSeg, dur: dur, size: size, buf: make([]byte, perSeg*int(size))}
}

// headCounter counts everything written and keeps the first max bytes.
type headCounter struct {
	n    int64
	head []byte
	max  int
}

func (h *headCounter) Write(p []byte) (int, error) {
	if room := h.max - len(h.head); room > 0 {
		h.head = append(h.head, p[:min(room, len(p))]...)
	}
	h.n += int64(len(p))
	return len(p), nil
}

func TestHugeFilesUse64BitOffsets(t *testing.T) {
	const mib = 1 << 20
	tests := []struct {
		name    string
		segs    int    // segments of 32 MiB
		lastLow uint32 // bytes the last sample is short of 1 MiB
		large   bool
	}{
		// 4096 samples of 1 MiB are exactly 4 GiB of payload; the box is
		// 8 bytes more, so it is over the 32-bit limit and needs a largesize.
		{"4 GiB", 128, 0, true},
		// payload + 8 == 2^32: still needs a largesize.
		{"4 GiB minus 8 bytes", 128, 8, true},
		// payload + 8 == 2^32 - 1: fits.
		{"4 GiB minus 9 bytes", 128, 9, false},
		// Chunks that start beyond 4 GiB.
		{"4.1 GiB", 131, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGen(vspec(32, 16, 16, "a"), tc.segs, 32, 1, mib)
			g.lastLow = tc.lastLow
			l, err := Plan(context.Background(), []Track{g})
			if err != nil {
				t.Fatal(err)
			}
			hc := &headCounter{max: 1 << 20}
			n, err := l.WriteTo(context.Background(), hc, nil)
			if err != nil {
				t.Fatal(err)
			}
			if n != hc.n || n != l.Size() {
				t.Fatalf("wrote %d, counted %d, Size %d", n, hc.n, l.Size())
			}
			payload := l.payload
			if want := int64(tc.segs)*32*mib - int64(tc.lastLow); payload != want {
				t.Fatalf("payload %d, want %d", payload, want)
			}
			hdr := hc.head[l.dataFrom-l.mdatHdr : l.dataFrom]
			if tc.large {
				if l.mdatHdr != 16 || binary.BigEndian.Uint32(hdr) != 1 || string(hdr[4:8]) != "mdat" || binary.BigEndian.Uint64(hdr[8:]) != uint64(payload+16) {
					t.Errorf("mdat header % x, want a largesize of %d", hdr, payload+16)
				}
			} else if l.mdatHdr != 8 || binary.BigEndian.Uint32(hdr) != uint32(payload+8) || string(hdr[4:8]) != "mdat" {
				t.Errorf("mdat header % x, want size %d", hdr, payload+8)
			}

			// Read the chunk offsets back out of the moov.
			var offs []uint64
			_, err = mp4.ReadBoxStructure(bytes.NewReader(hc.head[:l.dataFrom]), func(h *mp4.ReadHandle) (any, error) {
				switch h.BoxInfo.Type {
				case mp4.BoxTypeMdat():
					return nil, nil
				case mp4.BoxTypeCo64():
					b, _, err := h.ReadPayload()
					if err != nil {
						return nil, err
					}
					offs = b.(*mp4.Co64).ChunkOffset
					return nil, nil
				case mp4.BoxTypeStco():
					t.Error("moov has an stco")
				case mp4.BoxTypeMoov(), mp4.BoxTypeTrak(), mp4.BoxTypeMdia(), mp4.BoxTypeMinf(), mp4.BoxTypeStbl():
					return h.Expand()
				}
				return nil, nil
			})
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				t.Fatalf("read moov: %v", err)
			}
			if len(offs) != tc.segs {
				t.Fatalf("%d chunk offsets, want %d", len(offs), tc.segs)
			}
			if offs[0] != uint64(l.dataFrom) {
				t.Errorf("first chunk at %d, want %d", offs[0], l.dataFrom)
			}
			last := offs[len(offs)-1]
			if tc.segs > 128 && last < 1<<32 {
				t.Errorf("last chunk offset %d fits 32 bits", last)
			}
			if want := uint64(l.Size()) - uint64(32*mib-int64(tc.lastLow)); last != want {
				t.Errorf("last chunk at %d, want %d", last, want)
			}
		})
	}
}

// Six hours of 30 fps video with B-frame offsets and 48 kHz audio: the plan
// keeps columns, not fragments, and writing holds one segment per track.
func TestSixHoursStaysSmall(t *testing.T) {
	if testing.Short() {
		t.Skip("six hours of samples")
	}
	const hours = 6
	video := newGen(vspec(90000, 16, 16, "a"), hours*1800, 60, 3000, 100)
	video.gop = 60
	video.cts = []int64{6000, 12000, 3000, 9000, 0, 3000}
	audio := newGen(aspec(48000, 2, 48000, "a"), hours*3600*48000/1024/94+1, 94, 1024, 100)
	// The audio needs no more than the video's span.

	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	base := heap()
	l, err := Plan(context.Background(), []Track{video, audio})
	if err != nil {
		t.Fatal(err)
	}
	const ceiling = 32 << 20
	planned := heap() - base
	t.Logf("plan holds %.1f MiB for %d video and %d audio samples", float64(planned)/(1<<20), video.segs*60, audio.segs*94)
	if planned > ceiling {
		t.Errorf("plan holds %d MiB, want at most %d", planned>>20, ceiling>>20)
	}

	var peak uint64
	calls := 0
	n, err := l.WriteTo(context.Background(), io.Discard, func(done, total int64) {
		if calls++; calls%4096 == 0 {
			peak = max(peak, heap()-base)
		}
	})
	if err != nil || n != l.Size() {
		t.Fatalf("WriteTo: %d of %d bytes, %v", n, l.Size(), err)
	}
	t.Logf("heap peaked at %.1f MiB while writing %d chunks", float64(peak)/(1<<20), calls)
	if peak > ceiling {
		t.Errorf("writing held %d MiB, want at most %d", peak>>20, ceiling>>20)
	}
}

// Durations past 2^32 ticks need version 1 of mvhd, tkhd, mdhd and elst.
func TestLongDurationsUseVersion1Headers(t *testing.T) {
	// Two samples of 2^32-1 ticks at 1 tick per second.
	g := newGen(vspec(1, 16, 16, "a"), 2, 1, 1<<32-1, 4)
	g.cts = []int64{2_000_000_000}
	data, _ := mux(t, g)
	f := readOut(t, data)
	tr := f.Tracks[0]
	want := uint64(2) * (1<<32 - 1)
	if tr.MdhdVersion != 1 || tr.MdhdDuration != want {
		t.Errorf("mdhd version %d duration %d, want version 1 and %d", tr.MdhdVersion, tr.MdhdDuration, want)
	}
	if f.MvhdVersion != 1 || f.MovieDuration != want*1000 {
		t.Errorf("mvhd version %d duration %d, want version 1 and %d", f.MvhdVersion, f.MovieDuration, want*1000)
	}
	if tr.TkhdVersion != 1 || tr.TkhdDuration != want*1000 {
		t.Errorf("tkhd version %d duration %d", tr.TkhdVersion, tr.TkhdDuration)
	}
	if tr.ElstVersion != 1 || len(tr.Edits) != 1 || tr.Edits[0].MediaTime != 2_000_000_000 || tr.Edits[0].Dur != want*1000 {
		t.Errorf("elst version %d edits %+v", tr.ElstVersion, tr.Edits)
	}
	// Small files stay on version 0.
	small := readOut(t, func() []byte { d, _ := mux(t, newGen(vspec(1000, 16, 16, "a"), 1, 2, 10, 4)); return d }())
	if small.MvhdVersion != 0 || small.Tracks[0].MdhdVersion != 0 || small.Tracks[0].TkhdVersion != 0 {
		t.Errorf("small file versions mvhd=%d mdhd=%d tkhd=%d", small.MvhdVersion, small.Tracks[0].MdhdVersion, small.Tracks[0].TkhdVersion)
	}
}
