package mp4mux

import (
	"context"
	"encoding/binary"
	"slices"

	"github.com/a840817a/sluice/internal/cenc/cenctest"
)

// memTrack is a Track over prepared fragments.
type memTrack struct {
	spec  TrackSpec
	refs  []SegmentRef
	frags []Fragment
}

func (m *memTrack) Spec() TrackSpec        { return m.spec }
func (m *memTrack) Segments() []SegmentRef { return m.refs }
func (m *memTrack) Read(_ context.Context, i int, payload bool) (Fragment, error) {
	f := m.frags[i]
	if !payload {
		f.Data = nil
	}
	return f, nil
}

// add appends a segment of stretch st.
func (m *memTrack) add(st int, f Fragment) *memTrack {
	m.refs = append(m.refs, SegmentRef{Stretch: st})
	m.frags = append(m.frags, f)
	return m
}

// addSpec appends a segment that starts a new init.
func (m *memTrack) addSpec(st int, spec TrackSpec, f Fragment) *memTrack {
	m.refs = append(m.refs, SegmentRef{Stretch: st, Spec: &spec})
	m.frags = append(m.frags, f)
	return m
}

// seed numbers the fill byte of generated samples, so every sample in a test
// has its own bytes.
var seed byte

// frag builds a fragment from samples; sizes decide the data, which is
// filled with a byte unique to each sample.
func frag(base int64, ss ...Sample) Fragment {
	f := Fragment{BaseDTS: base}
	for _, s := range ss {
		seed++
		s.Off = len(f.Data)
		f.Data = append(f.Data, slices.Repeat([]byte{seed}, int(s.Size))...)
		f.Samples = append(f.Samples, s)
	}
	return f
}

// samples returns n samples of the same size and duration; every gop-th is a
// sync sample (gop 0: all).
func samples(n int, dur, size uint32, gop int) []Sample {
	out := make([]Sample, n)
	for i := range out {
		out[i] = Sample{Size: size, Dur: dur, Sync: gop == 0 || i%gop == 0, Desc: 1}
	}
	return out
}

func sampleEntry(fourcc string, fixed []byte, kids ...[]byte) []byte {
	var body []byte
	body = append(body, fixed...)
	for _, k := range kids {
		body = append(body, k...)
	}
	return cenctest.Box(fourcc, body)
}

func visualFixedBytes(w, h uint16) []byte {
	b := make([]byte, visualFixed)
	b[7] = 1 // data_reference_index
	binary.BigEndian.PutUint16(b[24:], w)
	binary.BigEndian.PutUint16(b[26:], h)
	return b
}

func audioFixedBytes(ch uint16, rate uint32) []byte {
	b := make([]byte, 28)
	b[7] = 1
	binary.BigEndian.PutUint16(b[16:], ch)
	binary.BigEndian.PutUint16(b[18:], 16)
	binary.BigEndian.PutUint32(b[24:], rate<<16)
	return b
}

func stsdOf(entries ...[]byte) []byte {
	body := append(be32(0), be32(uint32(len(entries)))...)
	for _, e := range entries {
		body = append(body, e...)
	}
	return cenctest.Box("stsd", body)
}

// vspec is an AVC video spec; cfg is the avcC payload.
func vspec(ts uint32, w, h uint16, cfg string) TrackSpec {
	return TrackSpec{Handler: "vide", Timescale: ts, Width: uint32(w), Height: uint32(h),
		Stsd: stsdOf(sampleEntry("avc1", visualFixedBytes(w, h), cenctest.Box("avcC", []byte(cfg))))}
}

// aspec is an AAC audio spec.
func aspec(ts uint32, ch uint16, rate uint32, cfg string) TrackSpec {
	return TrackSpec{Handler: "soun", Timescale: ts,
		Stsd: stsdOf(sampleEntry("mp4a", audioFixedBytes(ch, rate), cenctest.Box("esds", []byte(cfg))))}
}
