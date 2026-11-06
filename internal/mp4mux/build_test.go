package mp4mux

import (
	"encoding/binary"
	"slices"

	"github.com/a840817a/sluice/internal/cenc/cenctest"
)

// Builders for synthetic fragments. Sample j (counting from 0 across the
// whole segment) is filled with byte(j+1), so a test can tell which bytes a
// parsed sample points at.

type tsmp struct {
	dur, size, flags uint32
	cts              int32
}

type trunSpec struct {
	ver      uint8
	flags    uint32 // field flags; 0x1 (data_offset) is added unless noOffset
	noOffset bool
	first    uint32 // first_sample_flags, written when flags has 0x4
	s        []tsmp
}

type trafSpec struct {
	id               uint32
	flags            uint32
	sdi              uint32
	dur, size, sflag uint32
	tfdt             int64 // -1 writes no tfdt
	tfdtV0           bool
	truns            []trunSpec
	extra            [][]byte // boxes appended to the traf
}

type moofSpec struct {
	trafs []trafSpec
	// pre and post are top-level boxes before the moof and after the mdat.
	pre, post [][]byte
}

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func tfhdBox(t trafSpec, base uint64) []byte {
	b := be32(t.flags) // version 0
	b = append(b, be32(t.id)...)
	if t.flags&0x1 != 0 {
		b = binary.BigEndian.AppendUint64(b, base)
	}
	if t.flags&0x2 != 0 {
		b = append(b, be32(t.sdi)...)
	}
	if t.flags&0x8 != 0 {
		b = append(b, be32(t.dur)...)
	}
	if t.flags&0x10 != 0 {
		b = append(b, be32(t.size)...)
	}
	if t.flags&0x20 != 0 {
		b = append(b, be32(t.sflag)...)
	}
	return cenctest.Box("tfhd", b)
}

func tfdtBox(t trafSpec) []byte {
	if t.tfdtV0 {
		return cenctest.Box("tfdt", append(be32(0), be32(uint32(t.tfdt))...))
	}
	b := be32(1 << 24)
	return cenctest.Box("tfdt", binary.BigEndian.AppendUint64(b, uint64(t.tfdt)))
}

func trunBox(r trunSpec, offset int32) []byte {
	flags := r.flags
	if !r.noOffset {
		flags |= 0x1
	}
	b := be32(uint32(r.ver)<<24 | flags)
	b = append(b, be32(uint32(len(r.s)))...)
	if flags&0x1 != 0 {
		b = append(b, be32(uint32(offset))...)
	}
	if flags&0x4 != 0 {
		b = append(b, be32(r.first)...)
	}
	for _, s := range r.s {
		if flags&0x100 != 0 {
			b = append(b, be32(s.dur)...)
		}
		if flags&0x200 != 0 {
			b = append(b, be32(s.size)...)
		}
		if flags&0x400 != 0 {
			b = append(b, be32(s.flags)...)
		}
		if flags&0x800 != 0 {
			b = append(b, be32(uint32(s.cts))...)
		}
	}
	return cenctest.Box("trun", b)
}

// buildSegment lays out one moof and mdat per entry of moofs. trexSize is
// the size a sample gets when neither trun nor tfhd set one.
func buildSegment(moofs []moofSpec, trexSize uint32) []byte {
	var seg []byte
	counter := 0
	for _, m := range moofs {
		for _, p := range m.pre {
			seg = append(seg, p...)
		}
		moofStart := len(seg)
		build := func(dataStart int) ([]byte, []byte) {
			var kids []byte
			var mdat []byte
			pos := dataStart
			ctr := counter
			prevEnd := 0
			for i, t := range m.trafs {
				// Where this traf's offsets count from.
				var base int
				switch {
				case t.flags&0x1 != 0:
					base = pos
				case t.flags&0x20000 != 0 || i == 0:
					base = moofStart
				default:
					base = prevEnd
				}
				var tk []byte
				tk = append(tk, tfhdBox(t, uint64(pos))...)
				if t.tfdt >= 0 {
					tk = append(tk, tfdtBox(t)...)
				}
				for _, r := range t.truns {
					tk = append(tk, trunBox(r, int32(pos-base))...)
					for _, s := range r.s {
						size := int(s.size)
						if r.flags&0x200 == 0 {
							size = int(trexSize)
							if t.flags&0x10 != 0 {
								size = int(t.size)
							}
						}
						mdat = append(mdat, slices.Repeat([]byte{byte(ctr + 1)}, size)...)
						ctr++
						pos += size
					}
				}
				prevEnd = pos
				for _, e := range t.extra {
					tk = append(tk, e...)
				}
				kids = append(kids, cenctest.Box("traf", tk)...)
			}
			moof := cenctest.Box("moof", append(cenctest.Box("mfhd", be32(0)), kids...))
			return moof, mdat
		}
		moof, _ := build(0)
		moof, mdat := build(moofStart + len(moof) + 8)
		for _, t := range m.trafs {
			for _, r := range t.truns {
				counter += len(r.s)
			}
		}
		seg = append(seg, moof...)
		seg = append(seg, cenctest.Box("mdat", mdat)...)
		for _, p := range m.post {
			seg = append(seg, p...)
		}
	}
	return seg
}
