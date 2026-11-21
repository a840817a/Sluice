// Package mp4fragtest builds synthetic media segments for tests of the code
// that reads them. Sample j (counting from 0 across the whole segment) is
// filled with byte(j+1), so a test can tell which bytes a parsed sample
// points at.
package mp4fragtest

import (
	"encoding/binary"
	"slices"

	"github.com/a840817a/sluice/internal/mp4box"
)

// Sample is one trun entry.
type Sample struct {
	Dur, Size, Flags uint32
	CTS              int32
}

// Trun is one trun box.
type Trun struct {
	Ver      uint8
	Flags    uint32 // field flags; 0x1 (data_offset) is added unless NoOffset
	NoOffset bool
	First    uint32 // first_sample_flags, written when Flags has 0x4
	S        []Sample
}

// Traf is one traf box. Its tfhd carries the fields Flags selects: SDI, Dur,
// Size and SFlag; base_data_offset (0x1) is set to where the traf's data
// starts.
type Traf struct {
	ID               uint32
	Flags            uint32
	SDI              uint32
	Dur, Size, SFlag uint32
	TFDT             int64 // -1 writes no tfdt
	TFDTV0           bool
	Truns            []Trun
	Extra            [][]byte // boxes appended to the traf
}

// Moof is one moof and the mdat after it.
type Moof struct {
	Trafs []Traf
	// Pre and Post are top-level boxes before the moof and after the mdat.
	Pre, Post [][]byte
}

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func tfhdBox(t Traf, base uint64) []byte {
	b := be32(t.Flags) // version 0
	b = append(b, be32(t.ID)...)
	if t.Flags&0x1 != 0 {
		b = binary.BigEndian.AppendUint64(b, base)
	}
	if t.Flags&0x2 != 0 {
		b = append(b, be32(t.SDI)...)
	}
	if t.Flags&0x8 != 0 {
		b = append(b, be32(t.Dur)...)
	}
	if t.Flags&0x10 != 0 {
		b = append(b, be32(t.Size)...)
	}
	if t.Flags&0x20 != 0 {
		b = append(b, be32(t.SFlag)...)
	}
	return mp4box.Make("tfhd", b)
}

func tfdtBox(t Traf) []byte {
	if t.TFDTV0 {
		return mp4box.Make("tfdt", be32(0), be32(uint32(t.TFDT)))
	}
	return mp4box.Make("tfdt", binary.BigEndian.AppendUint64(be32(1<<24), uint64(t.TFDT)))
}

func trunBox(r Trun, offset int32) []byte {
	flags := r.Flags
	if !r.NoOffset {
		flags |= 0x1
	}
	b := be32(uint32(r.Ver)<<24 | flags)
	b = append(b, be32(uint32(len(r.S)))...)
	if flags&0x1 != 0 {
		b = append(b, be32(uint32(offset))...)
	}
	if flags&0x4 != 0 {
		b = append(b, be32(r.First)...)
	}
	for _, s := range r.S {
		if flags&0x100 != 0 {
			b = append(b, be32(s.Dur)...)
		}
		if flags&0x200 != 0 {
			b = append(b, be32(s.Size)...)
		}
		if flags&0x400 != 0 {
			b = append(b, be32(s.Flags)...)
		}
		if flags&0x800 != 0 {
			b = append(b, be32(uint32(s.CTS))...)
		}
	}
	return mp4box.Make("trun", b)
}

// Segment lays out one moof and mdat per entry of moofs. trexSize is the
// size a sample gets when neither trun nor tfhd set one.
func Segment(moofs []Moof, trexSize uint32) []byte {
	var seg []byte
	counter := 0
	for _, m := range moofs {
		for _, p := range m.Pre {
			seg = append(seg, p...)
		}
		moofStart := len(seg)
		build := func(dataStart int) ([]byte, []byte) {
			var kids []byte
			var mdat []byte
			pos := dataStart
			ctr := counter
			prevEnd := 0
			for i, t := range m.Trafs {
				// Where this traf's offsets count from.
				var base int
				switch {
				case t.Flags&0x1 != 0:
					base = pos
				case t.Flags&0x20000 != 0 || i == 0:
					base = moofStart
				default:
					base = prevEnd
				}
				var tk []byte
				tk = append(tk, tfhdBox(t, uint64(pos))...)
				if t.TFDT >= 0 {
					tk = append(tk, tfdtBox(t)...)
				}
				for _, r := range t.Truns {
					tk = append(tk, trunBox(r, int32(pos-base))...)
					for _, s := range r.S {
						size := int(s.Size)
						if r.Flags&0x200 == 0 {
							size = int(trexSize)
							if t.Flags&0x10 != 0 {
								size = int(t.Size)
							}
						}
						mdat = append(mdat, slices.Repeat([]byte{byte(ctr + 1)}, size)...)
						ctr++
						pos += size
					}
				}
				prevEnd = pos
				for _, e := range t.Extra {
					tk = append(tk, e...)
				}
				kids = append(kids, mp4box.Make("traf", tk)...)
			}
			moof := mp4box.Make("moof", mp4box.Make("mfhd", be32(0)), kids)
			return moof, mdat
		}
		moof, _ := build(0)
		moof, mdat := build(moofStart + len(moof) + 8)
		for _, t := range m.Trafs {
			for _, r := range t.Truns {
				counter += len(r.S)
			}
		}
		seg = append(seg, moof...)
		seg = append(seg, mp4box.Make("mdat", mdat)...)
		for _, p := range m.Post {
			seg = append(seg, p...)
		}
	}
	return seg
}
