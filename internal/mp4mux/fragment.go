package mp4mux

import (
	"encoding/binary"
	"math"

	"github.com/a840817a/sluice/internal/mp4frag"
)

// Trex is a track's mvex defaults, the last fallback of every per-sample
// field.
type Trex = mp4frag.Trex

// Init is a parsed init segment's description of one track.
type Init struct {
	Spec    TrackSpec
	TrackID uint32
	Trex    Trex
	// Tracks is how many traks the init segment this track came from has.
	// parseFragment renumbers a lone track's traf only when it is 1 (or 0,
	// an Init built by hand).
	Tracks int
	// trexes is the trex of every track of the init segment, by track ID,
	// for the implicit base of a traf that follows another track's.
	trexes map[uint32]Trex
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
			t := Trex{SampleDescriptionIndex: r.U32(), Duration: r.U32(), Size: r.U32(), Flags: r.U32()}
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
		in.trexes = trex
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

// parseFragment reads a media segment: every moof and mdat in data, for the
// track of in; the other tracks of a muxed segment are skipped (call it once
// per track). A segment whose trafs all carry one other track ID is read
// when the init has a single track (packagers renumber); in a multi-track
// init a track with no traf in the segment yields an empty Fragment. With withData the
// Fragment keeps data for Sample.Off to point into.
//
// The samples are mp4frag.Read's, each traf read with its own track's trex
// (Init.trex). free, senc, saiz, saio, sgpd, sbgp, uuid, styp, sidx, emsg
// and every other box are skipped.
func parseFragment(data []byte, in *Init, withData bool) (Fragment, error) {
	var f Fragment
	seg, err := mp4frag.Read(data, in.trex)
	if err != nil {
		return f, err
	}
	seen := map[uint32]bool{}
	for _, m := range seg.Moofs {
		for _, t := range m.Trafs {
			seen[t.TrackID] = true
		}
	}
	if len(seen) == 0 {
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

	have := false // a traf with samples has set BaseDTS
	var dts int64 // decode time after the last sample
	for _, m := range seg.Moofs {
		for _, t := range m.Trafs {
			if t.TrackID != want || t.DurationIsEmpty() || len(t.Samples) == 0 {
				continue // another track, or an empty fragment
			}
			for _, s := range t.Samples {
				if !seg.InMdat(s.Off, int(s.Size)) {
					return f, malformed("sample at %d (%d bytes) is outside mdat", s.Off, s.Size)
				}
			}
			tfdt, ok := child(t.Kids, "tfdt")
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
			for _, s := range t.Samples {
				f.Samples = append(f.Samples, Sample{Size: s.Size, Dur: s.Dur, CTS: s.CTS, Sync: s.Flags&0x10000 == 0,
					Desc: t.SampleDescriptionIndex, Off: s.Off})
				dts += int64(s.Dur)
			}
		}
	}
	if withData {
		f.Data = data
	}
	return f, nil
}

// trex is the trex parseFragment reads a traf of track id with: the init
// segment's entry for it, else, for an init of one track (which a segment
// may renumber), in's own; else none.
func (in *Init) trex(id uint32) Trex {
	if t, ok := in.trexes[id]; ok {
		return t
	}
	if in.Tracks <= 1 {
		return in.Trex
	}
	return Trex{}
}
