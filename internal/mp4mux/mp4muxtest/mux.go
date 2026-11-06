package mp4muxtest

import (
	"encoding/binary"
	"fmt"
)

// MuxInits combines single-track init segments into one init with a trak per
// input, as a muxed Representation has. The first trak of input i becomes
// track ID i+1 (its tkhd and trex are renumbered); ftyp, mvhd and every other
// box come from the first input, and the traks keep the sample entries they
// had, encrypted or not.
func MuxInits(inits ...[]byte) ([]byte, error) {
	if len(inits) == 0 {
		return nil, fmt.Errorf("no inits")
	}
	var head, moovKids, traks, trexes, tail []byte
	for i, init := range inits {
		top, err := boxes(init)
		if err != nil {
			return nil, err
		}
		moov, ok := find(top, "moov")
		if !ok {
			return nil, fmt.Errorf("init %d without moov", i)
		}
		kids, err := boxes(moov.body())
		if err != nil {
			return nil, err
		}
		trak, ok := find(kids, "trak")
		if !ok {
			return nil, fmt.Errorf("init %d without trak", i)
		}
		trak = box{trak.typ, append([]byte(nil), trak.raw...)}
		oldID, err := renumberTkhd(trak, uint32(i+1))
		if err != nil {
			return nil, err
		}
		traks = append(traks, trak.raw...)
		if mvex, ok := find(kids, "mvex"); ok {
			mk, err := boxes(mvex.body())
			if err != nil {
				return nil, err
			}
			for _, b := range mk {
				if b.typ == "trex" && len(b.raw) >= 16 && binary.BigEndian.Uint32(b.raw[12:]) == oldID {
					raw := append([]byte(nil), b.raw...)
					binary.BigEndian.PutUint32(raw[12:], uint32(i+1))
					trexes = append(trexes, raw...)
				}
			}
		}
		if i > 0 {
			continue
		}
		for _, b := range top {
			switch {
			case b.typ == "moov":
				for _, k := range kids {
					if k.typ != "trak" && k.typ != "mvex" {
						raw := append([]byte(nil), k.raw...)
						if k.typ == "mvhd" {
							if err := setNextTrackID(raw, uint32(len(inits)+1)); err != nil {
								return nil, err
							}
						}
						moovKids = append(moovKids, raw...)
					}
				}
			case len(moovKids) == 0:
				head = append(head, b.raw...)
			default:
				tail = append(tail, b.raw...)
			}
		}
	}
	mvex := wrap("mvex", trexes)
	moov := wrap("moov", append(append(append([]byte(nil), moovKids...), traks...), mvex...))
	return append(append(head, moov...), tail...), nil
}

// MuxSegments combines single-track media segments, each one moof and one
// mdat with trun data offsets relative to the moof, into one segment with a
// traf per input: input i becomes track ID i+1, in order. A nil input leaves
// that track out of the segment.
func MuxSegments(segs ...[]byte) ([]byte, error) {
	var seq []byte
	var trafs, mdat []byte
	type part struct {
		traf  []byte
		moofN int // size of the moof it came from
		shift int // payload bytes before its own in the new mdat
	}
	var parts []part
	var styp []byte
	for i, seg := range segs {
		if seg == nil {
			continue
		}
		top, err := boxes(seg)
		if err != nil {
			return nil, err
		}
		moof, ok := find(top, "moof")
		md, ok2 := find(top, "mdat")
		if !ok || !ok2 {
			return nil, fmt.Errorf("segment %d needs a moof and an mdat", i)
		}
		if styp == nil {
			if b, ok := find(top, "styp"); ok {
				styp = b.raw
			}
		}
		kids, err := boxes(moof.body())
		if err != nil {
			return nil, err
		}
		if mfhd, ok := find(kids, "mfhd"); ok && seq == nil {
			seq = mfhd.raw
		}
		traf, ok := find(kids, "traf")
		if !ok {
			return nil, fmt.Errorf("segment %d without traf", i)
		}
		raw := append([]byte(nil), traf.raw...)
		if err := renumberTraf(raw, uint32(i+1)); err != nil {
			return nil, err
		}
		parts = append(parts, part{traf: raw, moofN: len(moof.raw), shift: len(mdat)})
		mdat = append(mdat, md.body()...)
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("no segments")
	}
	moofN := 8 + len(seq)
	for _, p := range parts {
		moofN += len(p.traf)
	}
	for _, p := range parts {
		if err := shiftOffsets(p.traf, moofN-p.moofN+p.shift); err != nil {
			return nil, err
		}
		trafs = append(trafs, p.traf...)
	}
	out := append([]byte(nil), styp...)
	out = append(out, wrap("moof", append(append([]byte(nil), seq...), trafs...))...)
	return append(out, wrap("mdat", mdat)...), nil
}

type box struct {
	typ string
	raw []byte
}

func (b box) body() []byte { return b.raw[8:] }

func wrap(typ string, body []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(body)+8))
	out = append(out, typ...)
	return append(out, body...)
}

func boxes(b []byte) ([]box, error) {
	var out []box
	for len(b) > 0 {
		if len(b) < 8 {
			return nil, fmt.Errorf("truncated box header")
		}
		n := int(binary.BigEndian.Uint32(b))
		if n < 8 || n > len(b) {
			return nil, fmt.Errorf("box %q has size %d in %d bytes", b[4:8], n, len(b))
		}
		out = append(out, box{string(b[4:8]), b[:n]})
		b = b[n:]
	}
	return out, nil
}

func find(bs []box, typ string) (box, bool) {
	for _, b := range bs {
		if b.typ == typ {
			return b, true
		}
	}
	return box{}, false
}

// renumberTkhd rewrites trak's track ID in place and returns the old one.
func renumberTkhd(trak box, id uint32) (uint32, error) {
	kids, err := boxes(trak.body())
	if err != nil {
		return 0, err
	}
	tkhd, ok := find(kids, "tkhd")
	if !ok || len(tkhd.raw) < 24 {
		return 0, fmt.Errorf("trak without tkhd")
	}
	at := 8 + 4 + 8 // header, version+flags, creation+modification
	if tkhd.raw[8] == 1 {
		at = 8 + 4 + 16
	}
	old := binary.BigEndian.Uint32(tkhd.raw[at:])
	binary.BigEndian.PutUint32(tkhd.raw[at:], id)
	return old, nil
}

func setNextTrackID(mvhd []byte, id uint32) error {
	at := 8 + 4 + 96 - 4 // v0: next_track_ID is the last u32 of a 100-byte body
	if mvhd[8] == 1 {
		at += 12
	}
	if len(mvhd) < at+4 {
		return fmt.Errorf("short mvhd")
	}
	binary.BigEndian.PutUint32(mvhd[at:], id)
	return nil
}

// renumberTraf sets the traf's track ID and makes its offsets relative to
// the moof.
func renumberTraf(traf []byte, id uint32) error {
	kids, err := boxes(traf[8:])
	if err != nil {
		return err
	}
	tfhd, ok := find(kids, "tfhd")
	if !ok {
		return fmt.Errorf("traf without tfhd")
	}
	if tfhd.raw[11]&0x1 != 0 {
		return fmt.Errorf("tfhd with a base_data_offset")
	}
	tfhd.raw[9] |= 0x02 // default-base-is-moof (0x020000)
	binary.BigEndian.PutUint32(tfhd.raw[12:], id)
	return nil
}

// shiftOffsets adds delta to the data offset of every trun in traf.
func shiftOffsets(traf []byte, delta int) error {
	kids, err := boxes(traf[8:])
	if err != nil {
		return err
	}
	for _, k := range kids {
		if k.typ != "trun" {
			continue
		}
		if k.raw[11]&0x1 == 0 {
			return fmt.Errorf("trun without data_offset")
		}
		off := int32(binary.BigEndian.Uint32(k.raw[16:]))
		binary.BigEndian.PutUint32(k.raw[16:], uint32(int32(delta)+off))
	}
	return nil
}
