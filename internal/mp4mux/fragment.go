package mp4mux

import (
	"encoding/binary"
	"math"
)

// Trex is a track's mvex defaults, the last fallback of every per-sample
// field.
type Trex struct {
	SampleDescriptionIndex uint32
	Duration               uint32
	Size                   uint32
	Flags                  uint32
}

// Init is a parsed init segment's description of one track.
type Init struct {
	Spec    TrackSpec
	TrackID uint32
	Trex    Trex
	// Tracks is how many traks the init segment this track came from has.
	// parseFragment renumbers a lone track's traf only when it is 1 (or 0,
	// an Init built by hand).
	Tracks int
}

// parseInit reads an init segment of one track. mvex, pssh, udta and every
// other box the output does not copy are ignored. An init with several
// tracks is ParseInits's.
func parseInit(data []byte) (*Init, error) {
	ins, err := ParseInits(data)
	if err != nil {
		return nil, err
	}
	if len(ins) != 1 {
		return nil, malformed("init has %d tracks, want 1", len(ins))
	}
	return ins[0], nil
}

// ParseInits reads an init segment of any number of tracks (a muxed
// Representation has one per elementary stream) and returns one Init per
// trak, in trak order.
func ParseInits(data []byte) ([]*Init, error) {
	top, err := parseBoxes(data, 0, len(data))
	if err != nil {
		return nil, err
	}
	moov, ok := child(top, "moov")
	if !ok {
		return nil, malformed("init without moov")
	}
	kids, err := children(data, moov, 0)
	if err != nil {
		return nil, err
	}
	trex := map[uint32]Trex{}
	if mvex, ok := child(kids, "mvex"); ok {
		mx, err := children(data, mvex, 0)
		if err != nil {
			return nil, err
		}
		for _, b := range mx {
			if b.Type != "trex" {
				continue
			}
			r := newReader(data, b.Body+4, b.End)
			id := r.U32()
			t := Trex{r.U32(), r.U32(), r.U32(), r.U32()}
			if r.Err != nil {
				return nil, r.Err
			}
			trex[id] = t
		}
	}
	var out []*Init
	for _, k := range kids {
		if k.Type != "trak" {
			continue
		}
		in, err := parseTrak(data, k)
		if err != nil {
			return nil, err
		}
		in.Trex = trex[in.TrackID]
		out = append(out, in)
	}
	if len(out) == 0 {
		return nil, malformed("init has 0 tracks, want 1")
	}
	for _, in := range out {
		in.Tracks = len(out)
	}
	return out, nil
}

// parseTrak reads one trak box (everything but its trex).
func parseTrak(data []byte, trak box) (*Init, error) {
	in := &Init{}
	tk, err := children(data, trak, 0)
	if err != nil {
		return nil, err
	}
	tkhd, ok := child(tk, "tkhd")
	if !ok {
		return nil, malformed("trak without tkhd")
	}
	ver, _, err := fullHeader(data, tkhd)
	if err != nil {
		return nil, err
	}
	r := newReader(data, tkhd.Body+4, tkhd.End)
	if ver == 1 {
		r.Take(16)
	} else {
		r.Take(8)
	}
	in.TrackID = r.U32()
	if r.Err != nil || tkhd.End-tkhd.Body < 8 {
		return nil, malformed("tkhd too short")
	}
	in.Spec.Width = binary.BigEndian.Uint32(data[tkhd.End-8:]) >> 16
	in.Spec.Height = binary.BigEndian.Uint32(data[tkhd.End-4:]) >> 16

	if edts, ok := child(tk, "edts"); ok {
		if in.Spec.MediaTime, err = readMediaTime(data, edts); err != nil {
			return nil, err
		}
	}
	mdia, ok := child(tk, "mdia")
	if !ok {
		return nil, malformed("trak without mdia")
	}
	md, err := children(data, mdia, 0)
	if err != nil {
		return nil, err
	}
	mdhd, ok := child(md, "mdhd")
	if !ok {
		return nil, malformed("mdia without mdhd")
	}
	ver, _, err = fullHeader(data, mdhd)
	if err != nil {
		return nil, err
	}
	r = newReader(data, mdhd.Body+4, mdhd.End)
	if ver == 1 {
		r.Take(16)
		in.Spec.Timescale = r.U32()
		r.Take(8)
	} else {
		r.Take(8)
		in.Spec.Timescale = r.U32()
		r.Take(4)
	}
	lang := r.U16()
	if r.Err != nil {
		return nil, r.Err
	}
	if in.Spec.Timescale == 0 {
		return nil, malformed("mdhd timescale is zero")
	}
	if l := string([]byte{byte(lang>>10&31) + 0x60, byte(lang>>5&31) + 0x60, byte(lang&31) + 0x60}); l != "und" {
		in.Spec.Language = l
	}
	hdlr, ok := child(md, "hdlr")
	if !ok || hdlr.End-hdlr.Body < 12 {
		return nil, malformed("mdia without hdlr")
	}
	in.Spec.Handler = string(data[hdlr.Body+8 : hdlr.Body+12])
	in.Spec.Hdlr = clone(data[hdlr.Start:hdlr.End])

	minf, ok := child(md, "minf")
	if !ok {
		return nil, malformed("mdia without minf")
	}
	mf, err := children(data, minf, 0)
	if err != nil {
		return nil, err
	}
	for _, b := range mf {
		switch b.Type {
		case "vmhd", "smhd", "nmhd", "hmhd", "sthd":
			if in.Spec.MediaHeader == nil {
				in.Spec.MediaHeader = clone(data[b.Start:b.End])
			}
		}
	}
	stbl, ok := child(mf, "stbl")
	if !ok {
		return nil, malformed("minf without stbl")
	}
	sb, err := children(data, stbl, 0)
	if err != nil {
		return nil, err
	}
	stsd, ok := child(sb, "stsd")
	if !ok {
		return nil, malformed("stbl without stsd")
	}
	in.Spec.Stsd = clone(data[stsd.Start:stsd.End])
	if _, err := stsdEntries(in.Spec.Stsd); err != nil {
		return nil, err
	}
	return in, nil
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }

// readMediaTime returns the media_time of the first edit that is not empty.
func readMediaTime(data []byte, edts box) (int64, error) {
	kids, err := children(data, edts, 0)
	if err != nil {
		return 0, err
	}
	elst, ok := child(kids, "elst")
	if !ok {
		return 0, nil
	}
	ver, _, err := fullHeader(data, elst)
	if err != nil {
		return 0, err
	}
	r := newReader(data, elst.Body+4, elst.End)
	n := r.U32()
	for range n {
		var mt int64
		if ver == 1 {
			r.U64()
			mt = int64(r.U64())
			r.U32()
		} else {
			r.U32()
			mt = int64(int32(r.U32()))
			r.U32()
		}
		if r.Err != nil {
			return 0, r.Err
		}
		if mt != -1 {
			return mt, nil
		}
	}
	return 0, nil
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

func readTfhd(data []byte, b box) (tfhd, error) {
	var h tfhd
	_, flags, err := fullHeader(data, b)
	if err != nil {
		return h, err
	}
	h.flags = flags
	r := newReader(data, b.Body+4, b.End)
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

// trafInfo is one traf found in a first pass over the segment.
type trafInfo struct {
	moof   box
	kids   []box
	h      tfhd
	first  bool // first traf of its moof
	prevID int  // index of the previous traf in the same moof, or -1
}

// parseFragment reads a media segment: every moof and mdat in data, for the
// track of in; the other tracks of a muxed segment are skipped (call it once
// per track). A segment whose trafs all carry one other track ID is read
// when the init has a single track (packagers renumber); in a multi-track
// init a track with no traf in the segment yields an empty Fragment. With withData the
// Fragment keeps data for Sample.Off to point into.
//
// Per-sample fields come from trun, then tfhd, then trex; the sample flags
// from trun, then the first-sample flags, then tfhd, then trex. A traf's
// data starts at its explicit base_data_offset, else the moof start (when
// default-base-is-moof is set or it is the moof's first traf), else where the
// previous traf ended. A trun without data_offset continues where the
// previous trun ended. free, senc, saiz, saio, sgpd, sbgp, uuid, styp, sidx,
// emsg and every other box are skipped.
func parseFragment(data []byte, in *Init, withData bool) (Fragment, error) {
	var f Fragment
	top, err := parseBoxes(data, 0, len(data))
	if err != nil {
		return f, err
	}
	var trafs []trafInfo
	var mdats [][2]int
	seen := map[uint32]bool{}
	for _, b := range top {
		switch b.Type {
		case "mdat":
			mdats = append(mdats, [2]int{b.Body, b.End})
		case "moof":
			kids, err := children(data, b, 0)
			if err != nil {
				return f, err
			}
			first := true
			for _, k := range kids {
				if k.Type != "traf" {
					continue
				}
				tk, err := children(data, k, 0)
				if err != nil {
					return f, err
				}
				hb, ok := child(tk, "tfhd")
				if !ok {
					return f, malformed("traf without tfhd")
				}
				h, err := readTfhd(data, hb)
				if err != nil {
					return f, err
				}
				seen[h.trackID] = true
				trafs = append(trafs, trafInfo{moof: b, kids: tk, h: h, first: first})
				first = false
			}
		}
	}
	if len(trafs) == 0 {
		return f, malformed("segment without a traf")
	}
	want := in.TrackID
	if !seen[want] {
		if in.Tracks > 1 {
			// A muxed segment need not carry every track.
			return f, nil
		}
		if len(seen) != 1 {
			return f, malformed("no traf for track %d", want)
		}
		for id := range seen {
			want = id
		}
	}

	var prevMoof box
	prevEnd := 0
	have := false // a traf with samples has set BaseDTS
	var dts int64 // decode time after the last sample
	for _, t := range trafs {
		if t.moof != prevMoof {
			prevMoof = t.moof
			prevEnd = 0
		}
		ours := t.h.trackID == want
		var base int
		switch {
		case t.h.flags&0x1 != 0:
			if t.h.base > uint64(len(data)) {
				return f, malformed("base_data_offset %d past segment end", t.h.base)
			}
			base = int(t.h.base)
		case t.h.flags&0x20000 != 0 || t.first:
			base = t.moof.Start
		default:
			base = prevEnd
		}
		def := runDefaults{}
		sdi := uint32(1)
		if ours {
			def = runDefaults{in.Trex.Duration, in.Trex.Size, in.Trex.Flags}
			if in.Trex.SampleDescriptionIndex != 0 {
				sdi = in.Trex.SampleDescriptionIndex
			}
		}
		if t.h.flags&0x8 != 0 {
			def.dur = t.h.dur
		}
		if t.h.flags&0x10 != 0 {
			def.size = t.h.size
		}
		if t.h.flags&0x20 != 0 {
			def.flags = t.h.sflags
		}
		if t.h.flags&0x2 != 0 {
			sdi = t.h.sdi
		}
		if sdi == 0 {
			sdi = 1
		}

		var samples []Sample
		pos := base
		for _, b := range t.kids {
			if b.Type != "trun" {
				continue
			}
			if pos, err = readTrun(data, b, base, pos, def, sdi, &samples); err != nil {
				return f, err
			}
		}
		prevEnd = pos
		if !ours || t.h.flags&0x10000 != 0 || len(samples) == 0 {
			continue // another track, or an empty fragment
		}
		for _, s := range samples {
			if !inside(mdats, s.Off, int(s.Size)) {
				return f, malformed("sample at %d (%d bytes) is outside mdat", s.Off, s.Size)
			}
		}
		tfdt, ok := child(t.kids, "tfdt")
		var base64 int64
		if ok {
			ver, _, err := fullHeader(data, tfdt)
			if err != nil {
				return f, err
			}
			r := newReader(data, tfdt.Body+4, tfdt.End)
			var v uint64
			if ver == 1 {
				v = r.U64()
			} else {
				v = uint64(r.U32())
			}
			if r.Err != nil {
				return f, r.Err
			}
			if v > math.MaxInt64 {
				return f, malformed("tfdt %d out of range", v)
			}
			base64 = int64(v)
		}
		switch {
		case !have:
			if !ok {
				return f, malformed("traf without tfdt")
			}
			have = true
			f.BaseDTS, dts = base64, base64
		case ok && base64 != dts:
			// A later moof of the same segment: a gap lengthens the last
			// sample, a one-sample overlap shortens it.
			last := &f.Samples[len(f.Samples)-1]
			lastStart := dts - int64(last.Dur)
			if base64 < lastStart {
				return f, newError(CodeTimelineRegression, "tfdt %d is before the previous sample's start %d", base64, lastStart)
			}
			nd := base64 - lastStart
			if nd > math.MaxUint32 {
				return f, malformed("gap of %d ticks between fragments", nd)
			}
			last.Dur = uint32(nd)
			dts = base64
		}
		for _, s := range samples {
			dts += int64(s.Dur)
		}
		f.Samples = append(f.Samples, samples...)
	}
	if withData {
		f.Data = data
	}
	return f, nil
}

type runDefaults struct{ dur, size, flags uint32 }

// inside reports whether [off, off+size) lies in one mdat payload.
func inside(mdats [][2]int, off, size int) bool {
	for _, m := range mdats {
		if off >= m[0] && size >= 0 && off <= m[1] && size <= m[1]-off {
			return true
		}
	}
	return false
}

// readTrun appends a trun's samples. pos is where the previous trun's data
// ended; it is used when this trun has no data_offset.
func readTrun(data []byte, b box, base, pos int, def runDefaults, sdi uint32, out *[]Sample) (int, error) {
	ver, flags, err := fullHeader(data, b)
	if err != nil {
		return 0, err
	}
	r := newReader(data, b.Body+4, b.End)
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
	if per == 0 && count > 1<<20 || per > 0 && uint64(count)*uint64(per) > uint64(r.End-r.Off) {
		return 0, malformed("trun sample count %d runs past the box", count)
	}
	for i := range count {
		s := Sample{Dur: def.dur, Size: def.size, Desc: sdi, Off: pos}
		if flags&0x100 != 0 {
			s.Dur = r.U32()
		}
		if flags&0x200 != 0 {
			s.Size = r.U32()
		}
		sf := def.flags
		switch {
		case flags&0x400 != 0:
			sf = r.U32()
		case i == 0 && flags&0x4 != 0:
			sf = first
		}
		s.Sync = sf&0x10000 == 0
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
			return 0, malformed("sample of %d bytes at %d runs past the segment", s.Size, pos)
		}
		*out = append(*out, s)
		pos += int(s.Size)
	}
	return pos, r.Err
}
