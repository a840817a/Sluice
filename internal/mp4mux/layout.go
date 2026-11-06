package mp4mux

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

// movieTimescale is the mvhd timescale; edit lists count in it.
const movieTimescale = 1000

type chunkRef struct {
	track uint32
	idx   uint32
}

// Layout is a planned output file. Its size is exact.
type Layout struct {
	plans    []*trackPlan
	order    []chunkRef
	ftyp     []byte
	moov     part
	moovSize int64
	mdatHdr  int64 // 8, or 16 with a largesize
	payload  int64
	dataFrom int64 // file offset of the first sample byte
}

// Size is the exact number of bytes WriteTo writes.
func (l *Layout) Size() int64 { return l.dataFrom + l.payload }

func newLayout(plans []*trackPlan) (*Layout, error) {
	l := &Layout{plans: plans}
	if err := l.interleave(); err != nil {
		return nil, err
	}
	l.mdatHdr = 8
	if l.payload+8 > math.MaxUint32 {
		l.mdatHdr = 16
	}
	l.ftyp = l.buildFtyp()
	l.moov = l.buildMoov()
	l.moovSize = l.moov.size()
	if l.moovSize > math.MaxUint32 {
		return nil, fmt.Errorf("mp4mux: moov of %d bytes", l.moovSize)
	}
	l.dataFrom = int64(len(l.ftyp)) + l.moovSize + l.mdatHdr
	return l, nil
}

// interleave orders all chunks by output decode time (plus the track's
// initial delay, so tracks line up the way they play) and gives each its
// offset in the mdat payload.
func (l *Layout) interleave() error {
	next := make([]int, len(l.plans))
	var off uint64
	for {
		best := -1
		for i, p := range l.plans {
			if next[i] >= len(p.chunks) {
				continue
			}
			if best < 0 {
				best = i
				continue
			}
			a := l.plans[best]
			if cmpFrac(p.chunks[next[i]].start+p.delayTicks, p.outTs, a.chunks[next[best]].start+a.delayTicks, a.outTs) < 0 {
				best = i
			}
		}
		if best < 0 {
			break
		}
		c := &l.plans[best].chunks[next[best]]
		c.off = off
		off += c.size
		l.order = append(l.order, chunkRef{uint32(best), uint32(next[best])})
		next[best]++
	}
	if off > math.MaxInt64/2 {
		return fmt.Errorf("mp4mux: output of %d bytes", off)
	}
	l.payload = int64(off)
	return nil
}

func (l *Layout) buildFtyp() []byte {
	brands := []string{"isom", "iso2"}
	for _, p := range l.plans {
		ents, err := stsdEntries(p.spec.Stsd)
		if err != nil {
			continue
		}
		if b := codecBrand(ents[0].fourcc); b != "" && !contains(brands, b) {
			brands = append(brands, b)
		}
	}
	brands = append(brands, "mp41")
	body := []byte("isom\x00\x00\x02\x00")
	for _, b := range brands {
		body = append(body, b...)
	}
	return mkBox("ftyp", body)
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// part is a piece of the moov whose size is known before it is written, so
// the moov streams without being built in memory.
type part interface {
	size() int64
	write(w *bufio.Writer) error
}

type rawPart []byte

func (r rawPart) size() int64                 { return int64(len(r)) }
func (r rawPart) write(w *bufio.Writer) error { _, err := w.Write(r); return err }

type boxPart struct {
	typ  string
	kids []part
}

func (b boxPart) size() int64 {
	n := int64(8)
	for _, k := range b.kids {
		n += k.size()
	}
	return n
}

func (b boxPart) write(w *bufio.Writer) error {
	var h [8]byte
	binary.BigEndian.PutUint32(h[:], uint32(b.size()))
	copy(h[4:], b.typ)
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	for _, k := range b.kids {
		if err := k.write(w); err != nil {
			return err
		}
	}
	return nil
}

// tablePart is a full box of fixed-size entries written by emit.
type tablePart struct {
	typ  string
	head []byte // version, flags and the counts before the entries
	n    int64
	esz  int64
	emit func(w *bufio.Writer) error
}

func (t tablePart) size() int64 { return 8 + int64(len(t.head)) + t.n*t.esz }

func (t tablePart) write(w *bufio.Writer) error {
	var h [8]byte
	binary.BigEndian.PutUint32(h[:], uint32(t.size()))
	copy(h[4:], t.typ)
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	if _, err := w.Write(t.head); err != nil {
		return err
	}
	return t.emit(w)
}

func u32s(vs ...uint32) []byte {
	out := make([]byte, 0, 4*len(vs))
	for _, v := range vs {
		out = binary.BigEndian.AppendUint32(out, v)
	}
	return out
}

func (l *Layout) buildMoov() part {
	var maxDur int64
	kids := []part{nil}
	for i, p := range l.plans {
		maxDur = max(maxDur, p.presMovie)
		kids = append(kids, l.buildTrak(uint32(i+1), p))
	}
	kids[0] = rawPart(mvhd(maxDur, uint32(len(l.plans))+1))
	return boxPart{"moov", kids}
}

var matrix = u32s(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)

func mvhd(dur int64, nextID uint32) []byte {
	var b []byte
	if dur > math.MaxUint32 {
		b = u32s(1<<24, 0, 0, 0, 0, movieTimescale)
		b = binary.BigEndian.AppendUint64(b, uint64(dur))
	} else {
		b = u32s(0, 0, 0, movieTimescale, uint32(dur))
	}
	b = append(b, u32s(0x10000, 0x01000000, 0, 0)...) // rate, volume + reserved
	b = append(b, matrix...)
	b = append(b, make([]byte, 24)...)
	b = binary.BigEndian.AppendUint32(b, nextID)
	return mkBox("mvhd", b)
}

func tkhd(id uint32, dur int64, p *trackPlan) []byte {
	var b []byte
	if dur > math.MaxUint32 {
		b = u32s(1<<24|3, 0, 0, 0, 0, id, 0)
		b = binary.BigEndian.AppendUint64(b, uint64(dur))
	} else {
		b = u32s(3, 0, 0, id, 0, uint32(dur))
	}
	var alt, vol uint16
	if p.spec.Handler == "soun" {
		alt, vol = 1, 0x0100
	}
	b = append(b, make([]byte, 8)...)       // reserved
	b = binary.BigEndian.AppendUint16(b, 0) // layer
	b = binary.BigEndian.AppendUint16(b, alt)
	b = binary.BigEndian.AppendUint16(b, vol)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = append(b, matrix...)
	b = append(b, u32s(p.spec.Width<<16, p.spec.Height<<16)...)
	return mkBox("tkhd", b)
}

func mdhd(p *trackPlan) []byte {
	lang := uint16(0x55C4) // und
	if l := p.spec.Language; len(l) == 3 {
		ok := true
		for i := range 3 {
			ok = ok && l[i] >= 'a' && l[i] <= 'z'
		}
		if ok {
			lang = uint16(l[0]-0x60)<<10 | uint16(l[1]-0x60)<<5 | uint16(l[2]-0x60)
		}
	}
	var b []byte
	if p.end > math.MaxUint32 {
		b = u32s(1<<24, 0, 0, 0, 0, p.outTs)
		b = binary.BigEndian.AppendUint64(b, uint64(p.end))
	} else {
		b = u32s(0, 0, 0, p.outTs, uint32(p.end))
	}
	b = binary.BigEndian.AppendUint16(b, lang)
	b = binary.BigEndian.AppendUint16(b, 0)
	return mkBox("mdhd", b)
}

func elst(p *trackPlan) []byte {
	type edit struct{ dur, media int64 }
	var edits []edit
	if p.delayMovie > 0 {
		edits = append(edits, edit{p.delayMovie, -1})
	}
	edits = append(edits, edit{p.presMovie - p.delayMovie, p.mediaTime})
	wide := false
	for _, e := range edits {
		wide = wide || e.dur > math.MaxUint32 || e.media > math.MaxInt32
	}
	var b []byte
	if wide {
		b = u32s(1<<24, uint32(len(edits)))
	} else {
		b = u32s(0, uint32(len(edits)))
	}
	for _, e := range edits {
		if wide {
			b = binary.BigEndian.AppendUint64(b, uint64(e.dur))
			b = binary.BigEndian.AppendUint64(b, uint64(e.media))
		} else {
			b = binary.BigEndian.AppendUint32(b, uint32(e.dur))
			b = binary.BigEndian.AppendUint32(b, uint32(int32(e.media)))
		}
		b = append(b, u32s(0x10000)...) // media rate 1.0
	}
	return mkBox("edts", mkBox("elst", b))
}

func hdlr(p *trackPlan) []byte {
	if p.spec.Hdlr != nil {
		return p.spec.Hdlr
	}
	h := p.spec.Handler
	if len(h) != 4 {
		h = "vide"
	}
	return mkBox("hdlr", u32s(0, 0), []byte(h), make([]byte, 12), []byte("Sluice\x00"))
}

func mediaHeader(p *trackPlan) []byte {
	if p.spec.MediaHeader != nil {
		return p.spec.MediaHeader
	}
	switch p.spec.Handler {
	case "vide":
		return mkBox("vmhd", u32s(1), make([]byte, 8))
	case "soun":
		return mkBox("smhd", u32s(0), make([]byte, 4))
	}
	return mkBox("nmhd", u32s(0))
}

var dinf = mkBox("dinf", mkBox("dref", u32s(0, 1), mkBox("url ", u32s(1))))

func (l *Layout) buildTrak(id uint32, p *trackPlan) part {
	stbl := []part{rawPart(p.spec.Stsd), p.sttsPart()}
	if p.maxCTS+p.shift != 0 {
		stbl = append(stbl, p.cttsPart())
	}
	if p.spec.Handler == "vide" && p.nonSync {
		stbl = append(stbl, p.stssPart())
	}
	stbl = append(stbl, p.stszPart(), p.stscPart(), l.co64Part(p))
	kids := []part{rawPart(tkhd(id, p.presMovie, p))}
	if p.delayMovie > 0 || p.mediaTime > 0 {
		kids = append(kids, rawPart(elst(p)))
	}
	kids = append(kids, boxPart{"mdia", []part{
		rawPart(mdhd(p)),
		rawPart(hdlr(p)),
		boxPart{"minf", []part{rawPart(mediaHeader(p)), rawPart(dinf), boxPart{"stbl", stbl}}},
	}})
	return boxPart{"trak", kids}
}

func (p *trackPlan) sttsPart() part {
	return tablePart{typ: "stts", head: u32s(0, uint32(len(p.stts))), n: int64(len(p.stts)), esz: 8,
		emit: func(w *bufio.Writer) error {
			var b [8]byte
			for _, r := range p.stts {
				binary.BigEndian.PutUint32(b[:], r.n)
				binary.BigEndian.PutUint32(b[4:], r.v)
				if _, err := w.Write(b[:]); err != nil {
					return err
				}
			}
			return nil
		}}
}

func (p *trackPlan) cttsPart() part {
	return tablePart{typ: "ctts", head: u32s(0, uint32(len(p.ctts))), n: int64(len(p.ctts)), esz: 8,
		emit: func(w *bufio.Writer) error {
			var b [8]byte
			for _, r := range p.ctts {
				binary.BigEndian.PutUint32(b[:], r.n)
				binary.BigEndian.PutUint32(b[4:], uint32(int64(r.v)+p.shift))
				if _, err := w.Write(b[:]); err != nil {
					return err
				}
			}
			return nil
		}}
}

func (p *trackPlan) stssPart() part {
	return tablePart{typ: "stss", head: u32s(0, uint32(len(p.stss))), n: int64(len(p.stss)), esz: 4,
		emit: func(w *bufio.Writer) error {
			var b [4]byte
			for _, v := range p.stss {
				binary.BigEndian.PutUint32(b[:], v)
				if _, err := w.Write(b[:]); err != nil {
					return err
				}
			}
			return nil
		}}
}

func (p *trackPlan) stszPart() part {
	return tablePart{typ: "stsz", head: u32s(0, 0, p.nSamples), n: int64(len(p.stsz)), esz: 4,
		emit: func(w *bufio.Writer) error {
			var b [4]byte
			for _, v := range p.stsz {
				binary.BigEndian.PutUint32(b[:], v)
				if _, err := w.Write(b[:]); err != nil {
					return err
				}
			}
			return nil
		}}
}

func (p *trackPlan) stscPart() part {
	return tablePart{typ: "stsc", head: u32s(0, uint32(len(p.stsc))), n: int64(len(p.stsc)), esz: 12,
		emit: func(w *bufio.Writer) error {
			for _, r := range p.stsc {
				if _, err := w.Write(u32s(r.first, r.per, r.desc)); err != nil {
					return err
				}
			}
			return nil
		}}
}

// co64Part always uses 64-bit offsets, so the moov's size does not depend
// on where the mdat lands.
func (l *Layout) co64Part(p *trackPlan) part {
	return tablePart{typ: "co64", head: u32s(0, uint32(len(p.chunks))), n: int64(len(p.chunks)), esz: 8,
		emit: func(w *bufio.Writer) error {
			var b [8]byte
			for i := range p.chunks {
				binary.BigEndian.PutUint64(b[:], uint64(l.dataFrom)+p.chunks[i].off)
				if _, err := w.Write(b[:]); err != nil {
					return err
				}
			}
			return nil
		}}
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// WriteTo writes the file (pass 2): ftyp, the moov, then the mdat with
// chunks interleaved by time. It loads one segment per track at a time and
// checks ctx once per chunk. progress, if not nil, is called after every
// chunk with the bytes written so far and the file size. It returns the
// bytes written.
func (l *Layout) WriteTo(ctx context.Context, w io.Writer, progress func(done, total int64)) (int64, error) {
	cw := &countWriter{w: w}
	bw := bufio.NewWriterSize(cw, 256<<10)
	total := l.Size()
	done := func() int64 { return cw.n + int64(bw.Buffered()) }
	fail := func(err error) (int64, error) {
		bw.Flush()
		return cw.n, err
	}

	if _, err := bw.Write(l.ftyp); err != nil {
		return fail(err)
	}
	if err := l.moov.write(bw); err != nil {
		return fail(err)
	}
	var h []byte
	if l.mdatHdr == 16 {
		h = binary.BigEndian.AppendUint32(h, 1)
		h = append(h, "mdat"...)
		h = binary.BigEndian.AppendUint64(h, uint64(l.payload+16))
	} else {
		h = binary.BigEndian.AppendUint32(h, uint32(l.payload+8))
		h = append(h, "mdat"...)
	}
	if _, err := bw.Write(h); err != nil {
		return fail(err)
	}

	type loaded struct {
		seg  int
		frag Fragment
		ok   bool
	}
	cur := make([]loaded, len(l.plans))
	for _, ref := range l.order {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		p := l.plans[ref.track]
		c := &p.chunks[ref.idx]
		ld := &cur[ref.track]
		if !ld.ok || ld.seg != int(c.seg) {
			*ld = loaded{} // drop the old segment before loading the next
			f, err := p.tr.Read(ctx, int(c.seg), true)
			if err != nil {
				return fail(fmt.Errorf("track %d segment %d: %w", ref.track, c.seg, err))
			}
			*ld = loaded{seg: int(c.seg), frag: f, ok: true}
		}
		f := ld.frag
		if int(c.inSeg)+int(c.count) > len(f.Samples) {
			return fail(fmt.Errorf("mp4mux: track %d segment %d changed between passes", ref.track, c.seg))
		}
		for i := range c.count {
			s := f.Samples[c.inSeg+i]
			if s.Size != p.stsz[c.first+i] {
				return fail(fmt.Errorf("mp4mux: track %d segment %d changed between passes", ref.track, c.seg))
			}
			if s.Off < 0 || s.Off > len(f.Data) || int(s.Size) > len(f.Data)-s.Off {
				return fail(fmt.Errorf("mp4mux: track %d segment %d: sample outside the segment data", ref.track, c.seg))
			}
			if _, err := bw.Write(f.Data[s.Off : s.Off+int(s.Size)]); err != nil {
				return fail(err)
			}
		}
		if progress != nil {
			progress(done(), total)
		}
	}
	if err := bw.Flush(); err != nil {
		return cw.n, err
	}
	if cw.n != total {
		return cw.n, fmt.Errorf("mp4mux: wrote %d bytes, planned %d", cw.n, total)
	}
	return cw.n, nil
}
