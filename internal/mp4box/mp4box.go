// Package mp4box walks and writes ISO BMFF boxes. It is the one box walker
// of the gateway's MP4 code (cenc, mp4mux, export, tsdemux) and knows nothing
// of what the boxes mean.
package mp4box

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// ErrMalformed is a box structure that cannot be parsed. The packages that
// parse boxes re-export it, so errors.Is matches whichever they return.
var ErrMalformed = errors.New("malformed fMP4")

// Malformed returns an error wrapping ErrMalformed with the formatted detail.
func Malformed(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, a...))
}

// Box is one box inside a byte slice. Offsets are absolute.
type Box struct {
	Type  string
	Start int // first byte of the header
	Body  int // first byte after the header (and after a uuid's usertype)
	End   int // one past the last byte
}

// Usertype returns a uuid box's 16-byte extended type.
func (b Box) Usertype(data []byte) [16]byte {
	var u [16]byte
	copy(u[:], data[b.Body-16:b.Body])
	return u
}

// Parse splits data[start:end] into boxes. Every box must fit exactly. On a
// malformed box it returns the boxes before it along with the error.
func Parse(data []byte, start, end int) ([]Box, error) {
	var out []Box
	for off := start; off < end; {
		if end-off < 8 {
			return out, Malformed("%d trailing bytes at offset %d", end-off, off)
		}
		size := uint64(binary.BigEndian.Uint32(data[off:]))
		typ := string(data[off+4 : off+8])
		hdr := 8
		switch size {
		case 0:
			size = uint64(end - off)
		case 1:
			if end-off < 16 {
				return out, Malformed("truncated largesize header of %q", typ)
			}
			size = binary.BigEndian.Uint64(data[off+8:])
			hdr = 16
		}
		if typ == "uuid" {
			hdr += 16
		}
		if size < uint64(hdr) || size > uint64(end-off) {
			return out, Malformed("box %q at offset %d has size %d, %d bytes available", typ, off, size, end-off)
		}
		out = append(out, Box{Type: typ, Start: off, Body: off + hdr, End: off + int(size)})
		off += int(size)
	}
	return out, nil
}

// Children returns the boxes inside b, which starts skip bytes into its body
// (a full box's version and flags, a sample entry's fixed fields).
func Children(data []byte, b Box, skip int) ([]Box, error) {
	if b.End-b.Body < skip {
		return nil, Malformed("box %q too short", b.Type)
	}
	return Parse(data, b.Body+skip, b.End)
}

// Child returns the first box of type typ in list.
func Child(list []Box, typ string) (Box, bool) {
	for _, b := range list {
		if b.Type == typ {
			return b, true
		}
	}
	return Box{}, false
}

// FullHeader returns a full box's version and flags.
func FullHeader(data []byte, b Box) (version uint8, flags uint32, err error) {
	if b.End-b.Body < 4 {
		return 0, 0, Malformed("full box %q too short", b.Type)
	}
	v := binary.BigEndian.Uint32(data[b.Body:])
	return uint8(v >> 24), v & 0xFFFFFF, nil
}

// Reader reads big-endian fields from a box body, recording the first overrun
// in Err.
type Reader struct {
	Data []byte
	Off  int
	End  int
	Err  error
}

// NewReader reads data[from:to].
func NewReader(data []byte, from, to int) *Reader { return &Reader{Data: data, Off: from, End: to} }

// Take returns the next n bytes, or nil and sets Err when fewer remain.
func (r *Reader) Take(n int) []byte {
	if r.Err != nil {
		return nil
	}
	if n < 0 || r.End-r.Off < n {
		r.Err = Malformed("field runs past end of box")
		return nil
	}
	b := r.Data[r.Off : r.Off+n]
	r.Off += n
	return b
}

func (r *Reader) U8() uint8 {
	if b := r.Take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *Reader) U16() uint16 {
	if b := r.Take(2); b != nil {
		return binary.BigEndian.Uint16(b)
	}
	return 0
}

func (r *Reader) U32() uint32 {
	if b := r.Take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (r *Reader) U64() uint64 {
	if b := r.Take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

// Make returns a box of type typ holding the concatenation of parts.
func Make(typ string, parts ...[]byte) []byte {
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
