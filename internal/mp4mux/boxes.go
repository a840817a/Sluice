package mp4mux

import "encoding/binary"

// box is one ISO BMFF box inside a byte slice. Offsets are absolute.
type box struct {
	typ   string
	start int // first byte of the header
	body  int // first byte after the header (and a uuid's usertype)
	end   int // one past the last byte
}

// parseBoxes splits data[start:end] into boxes. Every box must fit exactly.
func parseBoxes(data []byte, start, end int) ([]box, error) {
	var out []box
	for off := start; off < end; {
		if end-off < 8 {
			return nil, malformed("%d trailing bytes at offset %d", end-off, off)
		}
		size := uint64(binary.BigEndian.Uint32(data[off:]))
		typ := string(data[off+4 : off+8])
		hdr := 8
		switch size {
		case 0:
			size = uint64(end - off)
		case 1:
			if end-off < 16 {
				return nil, malformed("truncated largesize header of %q", typ)
			}
			size = binary.BigEndian.Uint64(data[off+8:])
			hdr = 16
		}
		if typ == "uuid" {
			hdr += 16
		}
		if size < uint64(hdr) || size > uint64(end-off) {
			return nil, malformed("box %q at offset %d has size %d, %d bytes available", typ, off, size, end-off)
		}
		out = append(out, box{typ: typ, start: off, body: off + hdr, end: off + int(size)})
		off += int(size)
	}
	return out, nil
}

// children returns the boxes inside b, which starts skip bytes into its body.
func children(data []byte, b box, skip int) ([]box, error) {
	if b.end-b.body < skip {
		return nil, malformed("box %q too short", b.typ)
	}
	return parseBoxes(data, b.body+skip, b.end)
}

func child(list []box, typ string) (box, bool) {
	for _, b := range list {
		if b.typ == typ {
			return b, true
		}
	}
	return box{}, false
}

// fullHeader returns a full box's version and flags.
func fullHeader(data []byte, b box) (version uint8, flags uint32, err error) {
	if b.end-b.body < 4 {
		return 0, 0, malformed("full box %q too short", b.typ)
	}
	v := binary.BigEndian.Uint32(data[b.body:])
	return uint8(v >> 24), v & 0xFFFFFF, nil
}

// reader reads big-endian fields from a box body, recording the first overrun.
type reader struct {
	data []byte
	off  int
	end  int
	err  error
}

func newReader(data []byte, from, to int) *reader { return &reader{data: data, off: from, end: to} }

func (r *reader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || r.end-r.off < n {
		r.err = malformed("field runs past end of box")
		return nil
	}
	b := r.data[r.off : r.off+n]
	r.off += n
	return b
}

func (r *reader) u16() uint16 {
	if b := r.take(2); b != nil {
		return binary.BigEndian.Uint16(b)
	}
	return 0
}

func (r *reader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

// mkBox returns a box of type typ holding the concatenation of parts.
func mkBox(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 8, n)
	binary.BigEndian.PutUint32(out, uint32(n))
	copy(out[4:], typ)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}
