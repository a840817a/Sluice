// Package mp4frag reads where the samples of a fragmented MP4 media segment
// are: every moof's track fragments, each sample's offset, size, duration,
// flags and composition offset. It is the one sample reader of cenc and
// mp4mux; what a sample means is theirs.
package mp4frag

import "github.com/a840817a/sluice/internal/mp4box"

// Trex is a track's mvex defaults, the last fallback of every per-sample
// field.
type Trex struct {
	SampleDescriptionIndex uint32
	Duration               uint32
	Size                   uint32
	Flags                  uint32
}

// Sample is one sample of a track fragment.
type Sample struct {
	// Off is where the sample's bytes start in the segment.
	Off  int
	Size uint32
	Dur  uint32
	// Flags are the sample flags: from trun, then its first_sample_flags
	// (first sample only), then tfhd, then trex.
	Flags uint32
	// CTS is the composition offset: presentation time minus decode time.
	CTS int64
}

// Traf is one track fragment.
type Traf struct {
	Box     mp4box.Box
	Kids    []mp4box.Box // the traf's children
	TrackID uint32
	Flags   uint32 // the tfhd flags
	// SampleDescriptionIndex is the 1-based stsd entry of every sample:
	// from tfhd, else trex; 0 from either means 1, so it is never 0.
	SampleDescriptionIndex uint32
	Samples                []Sample
}

// DurationIsEmpty reports tfhd's duration-is-empty flag: the fragment has
// no samples for its duration. Its truns are still read, and still move the
// implicit base of the next traf.
func (t Traf) DurationIsEmpty() bool { return t.Flags&0x10000 != 0 }

// Moof is one movie fragment.
type Moof struct {
	Box   mp4box.Box
	Kids  []mp4box.Box // the moof's children
	Trafs []Traf
}

// Segment is every movie fragment of a media segment, in order.
type Segment struct {
	Moofs []Moof
	mdats [][2]int // payload range of each mdat
}

// Read reads every moof and every traf in seg. trex returns the mvex
// defaults of a track; each traf uses its own track's.
//
// Per-sample fields come from trun, then tfhd, then trex. A traf's data
// starts at its explicit base_data_offset, else the moof start (when
// default-base-is-moof is set or it is the moof's first traf), else where
// the previous traf ended. A trun without data_offset continues where the
// previous trun ended. Every other box is skipped. Whether a sample lies in
// an mdat is the caller's to check, with InMdat.
func Read(seg []byte, trex func(trackID uint32) Trex) (Segment, error) {
	var s Segment
	top, err := mp4box.Parse(seg, 0, len(seg))
	if err != nil {
		return s, err
	}
	for _, b := range top {
		if b.Type == "mdat" {
			s.mdats = append(s.mdats, [2]int{b.Body, b.End})
		}
	}
	for _, b := range top {
		if b.Type != "moof" {
			continue
		}
		m := Moof{Box: b}
		if m.Kids, err = mp4box.Children(seg, b, 0); err != nil {
			return s, err
		}
		prevEnd := b.Start
		for _, k := range m.Kids {
			if k.Type != "traf" {
				continue
			}
			t, end, err := readTraf(seg, b, k, len(m.Trafs) == 0, prevEnd, trex)
			if err != nil {
				return s, err
			}
			prevEnd = end
			m.Trafs = append(m.Trafs, t)
		}
		s.Moofs = append(s.Moofs, m)
	}
	return s, nil
}

// InMdat reports whether [off, off+size) lies in one mdat payload.
func (s Segment) InMdat(off, size int) bool {
	for _, m := range s.mdats {
		if off >= m[0] && size >= 0 && off <= m[1] && size <= m[1]-off {
			return true
		}
	}
	return false
}

type tfhd struct {
	trackID uint32
	flags   uint32
	base    uint64
	sdi     uint32
	dur     uint32
	size    uint32
	sflags  uint32
}

func readTfhd(data []byte, b mp4box.Box) (tfhd, error) {
	var h tfhd
	_, flags, err := mp4box.FullHeader(data, b)
	if err != nil {
		return h, err
	}
	h.flags = flags
	r := mp4box.NewReader(data, b.Body+4, b.End)
	h.trackID = r.U32()
	if flags&0x1 != 0 {
		h.base = r.U64()
	}
	if flags&0x2 != 0 {
		h.sdi = r.U32()
	}
	if flags&0x8 != 0 {
		h.dur = r.U32()
	}
	if flags&0x10 != 0 {
		h.size = r.U32()
	}
	if flags&0x20 != 0 {
		h.sflags = r.U32()
	}
	return h, r.Err
}

// readTraf reads one traf of moof. end is where its data ends, for the next
// traf's implicit base.
func readTraf(seg []byte, moof, b mp4box.Box, first bool, prevEnd int, trex func(uint32) Trex) (t Traf, end int, err error) {
	t.Box = b
	if t.Kids, err = mp4box.Children(seg, b, 0); err != nil {
		return t, 0, err
	}
	hb, ok := mp4box.Child(t.Kids, "tfhd")
	if !ok {
		return t, 0, mp4box.Malformed("traf without tfhd")
	}
	h, err := readTfhd(seg, hb)
	if err != nil {
		return t, 0, err
	}
	t.TrackID, t.Flags = h.trackID, h.flags

	var base int
	switch {
	case h.flags&0x1 != 0:
		if h.base > uint64(len(seg)) {
			return t, 0, mp4box.Malformed("base_data_offset %d past segment end", h.base)
		}
		base = int(h.base)
	case h.flags&0x20000 != 0 || first:
		base = moof.Start
	default:
		base = prevEnd
	}

	def := trex(h.trackID)
	t.SampleDescriptionIndex = def.SampleDescriptionIndex
	if h.flags&0x2 != 0 {
		t.SampleDescriptionIndex = h.sdi
	}
	if t.SampleDescriptionIndex == 0 {
		t.SampleDescriptionIndex = 1
	}
	if h.flags&0x8 != 0 {
		def.Duration = h.dur
	}
	if h.flags&0x10 != 0 {
		def.Size = h.size
	}
	if h.flags&0x20 != 0 {
		def.Flags = h.sflags
	}

	pos := base
	for _, k := range t.Kids {
		if k.Type != "trun" {
			continue
		}
		if pos, err = readTrun(seg, k, base, pos, def, &t.Samples); err != nil {
			return t, 0, err
		}
	}
	return t, pos, nil
}

// readTrun appends a trun's samples. pos is where the previous trun's data
// ended; it is used when this trun has no data_offset.
func readTrun(data []byte, b mp4box.Box, base, pos int, def Trex, out *[]Sample) (int, error) {
	ver, flags, err := mp4box.FullHeader(data, b)
	if err != nil {
		return 0, err
	}
	r := mp4box.NewReader(data, b.Body+4, b.End)
	count := r.U32()
	if flags&0x1 != 0 {
		pos = base + int(int32(r.U32()))
	}
	var first uint32
	if flags&0x4 != 0 {
		first = r.U32()
	}
	if r.Err != nil {
		return 0, r.Err
	}
	per := 0
	for _, f := range []uint32{0x100, 0x200, 0x400, 0x800} {
		if flags&f != 0 {
			per += 4
		}
	}
	// A trun without per-sample fields describes any number of samples in
	// a few bytes; none can describe more samples than the segment has
	// bytes.
	if uint64(count) > uint64(len(data)) || per > 0 && uint64(count)*uint64(per) > uint64(r.End-r.Off) {
		return 0, mp4box.Malformed("trun sample count %d runs past the box", count)
	}
	for i := range count {
		s := Sample{Off: pos, Size: def.Size, Dur: def.Duration, Flags: def.Flags}
		if flags&0x100 != 0 {
			s.Dur = r.U32()
		}
		if flags&0x200 != 0 {
			s.Size = r.U32()
		}
		switch {
		case flags&0x400 != 0:
			s.Flags = r.U32()
		case i == 0 && flags&0x4 != 0:
			s.Flags = first
		}
		if flags&0x800 != 0 {
			v := r.U32()
			if ver == 0 {
				s.CTS = int64(v)
			} else {
				s.CTS = int64(int32(v))
			}
		}
		if r.Err != nil {
			return 0, r.Err
		}
		if pos < 0 || uint64(s.Size) > uint64(len(data)) || pos > len(data)-int(s.Size) {
			return 0, mp4box.Malformed("sample of %d bytes at %d runs past the segment", s.Size, pos)
		}
		*out = append(*out, s)
		pos += int(s.Size)
	}
	return pos, r.Err
}
