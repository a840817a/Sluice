// Package mp4codec names the codecs of an MP4 init segment as RFC 6381 codec
// strings, the form a DASH @codecs attribute and an HLS CODECS attribute take.
//
// A manifest needs these strings to let a player choose a track before it has
// fetched any media. An origin's manifest usually states them; an HLS media
// playlist given without its master playlist does not, and then the init
// segment the gateway stored is the only place left to read them from.
package mp4codec

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"strings"

	"github.com/a840817a/sluice/internal/mp4box"
)

// ErrMalformed is returned for a box structure that cannot be parsed.
var ErrMalformed = mp4box.ErrMalformed

// FromInit returns the codec string of each track in init, in the order the
// tracks appear in its moov. A track whose sample entry is not one of the
// formats this package names (AVC, HEVC, AAC and other MPEG-4 audio, MP3,
// AC-3, E-AC-3, Opus, FLAC) is left out rather than guessed at, since a wrong
// string makes a player refuse a track it could have played. A protected
// entry (encv, enca) is named by its original format.
func FromInit(init []byte) ([]string, error) {
	top, err := mp4box.Parse(init, 0, len(init))
	if err != nil {
		return nil, err
	}
	moov, ok := mp4box.Child(top, "moov")
	if !ok {
		return nil, mp4box.Malformed("no moov")
	}
	traks, err := mp4box.Children(init, moov, 0)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, trak := range traks {
		if trak.Type != "trak" {
			continue
		}
		entry, err := sampleEntry(init, trak)
		if err != nil {
			return nil, err
		}
		if c := entryCodec(init, entry); c != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

// sampleEntry returns the first sample entry of trak's stsd.
func sampleEntry(data []byte, trak mp4box.Box) (mp4box.Box, error) {
	b := trak
	for _, typ := range []string{"mdia", "minf", "stbl", "stsd"} {
		kids, err := mp4box.Children(data, b, 0)
		if err != nil {
			return mp4box.Box{}, err
		}
		next, ok := mp4box.Child(kids, typ)
		if !ok {
			return mp4box.Box{}, mp4box.Malformed("trak has no %s", typ)
		}
		b = next
	}
	// stsd is a full box followed by an entry count.
	entries, err := mp4box.Children(data, b, 8)
	if err != nil {
		return mp4box.Box{}, err
	}
	if len(entries) == 0 {
		return mp4box.Box{}, mp4box.Malformed("stsd has no sample entry")
	}
	return entries[0], nil
}

// visualFixed is the size of a visual sample entry's fields before its child
// boxes.
const visualFixed = 78

// audioFixed is the size of an audio sample entry's fields before its child
// boxes, which depends on the QuickTime sound description version.
func audioFixed(data []byte, e mp4box.Box) int {
	if e.End-e.Body < 10 {
		return e.End - e.Body
	}
	switch binary.BigEndian.Uint16(data[e.Body+8:]) {
	case 1:
		return 44
	case 2:
		return 64
	}
	return 28
}

// entryCodec names one sample entry, or returns "" for a format it does not
// name or an entry it cannot read.
func entryCodec(data []byte, e mp4box.Box) string {
	fourcc := e.Type
	var kids []mp4box.Box
	var err error
	switch fourcc {
	case "avc1", "avc3", "hvc1", "hev1", "encv":
		kids, err = mp4box.Children(data, e, visualFixed)
	default:
		kids, err = mp4box.Children(data, e, audioFixed(data, e))
	}
	if err != nil {
		return ""
	}
	if fourcc == "encv" || fourcc == "enca" {
		if fourcc = originalFormat(data, kids); fourcc == "" {
			return ""
		}
	}
	child := func(typ string) []byte {
		b, ok := mp4box.Child(kids, typ)
		if !ok {
			return nil
		}
		return data[b.Body:b.End]
	}
	switch fourcc {
	case "avc1", "avc3":
		return avcCodec(fourcc, child("avcC"))
	case "hvc1", "hev1":
		return hevcCodec(fourcc, child("hvcC"))
	case "mp4a":
		return mp4aCodec(child("esds"))
	case "ac-3", "ec-3":
		return fourcc
	case "Opus":
		return "opus"
	case "fLaC":
		return "flac"
	}
	return ""
}

// originalFormat returns the format a protected sample entry stands for, from
// its sinf/frma.
func originalFormat(data []byte, kids []mp4box.Box) string {
	sinf, ok := mp4box.Child(kids, "sinf")
	if !ok {
		return ""
	}
	sk, err := mp4box.Children(data, sinf, 0)
	if err != nil {
		return ""
	}
	frma, ok := mp4box.Child(sk, "frma")
	if !ok || frma.End-frma.Body != 4 {
		return ""
	}
	return string(data[frma.Body:frma.End])
}

// avcCodec is avc1.PPCCLL: the profile, constraint flags and level bytes of
// the AVCDecoderConfigurationRecord (ISO/IEC 14496-15).
func avcCodec(fourcc string, avcC []byte) string {
	if len(avcC) < 4 {
		return ""
	}
	return fmt.Sprintf("%s.%02X%02X%02X", fourcc, avcC[1], avcC[2], avcC[3])
}

// hevcCodec follows ISO/IEC 14496-15 Annex E: the profile space and profile,
// the compatibility flags in reverse bit order, the tier and level, and the
// constraint bytes up to the last non-zero one.
func hevcCodec(fourcc string, hvcC []byte) string {
	if len(hvcC) < 13 {
		return ""
	}
	space := hvcC[1] >> 6
	tier := "L"
	if hvcC[1]&0x20 != 0 {
		tier = "H"
	}
	profile := hvcC[1] & 0x1f
	compat := bits.Reverse32(binary.BigEndian.Uint32(hvcC[2:6]))
	constraints := hvcC[6:12]
	level := hvcC[12]

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s.%s%d.%X.%s%d", fourcc, []string{"", "A", "B", "C"}[space], profile, compat, tier, level)
	last := -1
	for i, c := range constraints {
		if c != 0 {
			last = i
		}
	}
	for _, c := range constraints[:last+1] {
		fmt.Fprintf(&sb, ".%X", c)
	}
	return sb.String()
}

// mp4aCodec is mp4a.40.N for MPEG-4 audio, N being the audio object type of
// the AudioSpecificConfig, and mp4a.OO for other object types (0x6B is MP3).
func mp4aCodec(esds []byte) string {
	if len(esds) < 4 {
		return ""
	}
	es, ok := descriptor(esds[4:], 0x03)
	if !ok || len(es) < 3 {
		return ""
	}
	flags := es[2]
	rest := es[3:]
	if flags&0x80 != 0 { // streamDependenceFlag
		rest = skip(rest, 2)
	}
	if flags&0x40 != 0 { // URL_Flag
		if len(rest) < 1 {
			return ""
		}
		rest = skip(rest, 1+int(rest[0]))
	}
	if flags&0x20 != 0 { // OCRstreamFlag
		rest = skip(rest, 2)
	}
	dc, ok := descriptor(rest, 0x04)
	if !ok || len(dc) < 13 {
		return ""
	}
	oti := dc[0]
	if oti != 0x40 {
		return fmt.Sprintf("mp4a.%02X", oti)
	}
	asc, ok := descriptor(dc[13:], 0x05)
	if !ok || len(asc) < 1 {
		return ""
	}
	aot := int(asc[0] >> 3)
	if aot == 31 {
		if len(asc) < 2 {
			return ""
		}
		aot = 32 + int(asc[0]&0x07)<<3 | int(asc[1]>>5)
	}
	return fmt.Sprintf("mp4a.40.%d", aot)
}

// descriptor finds the first MPEG-4 descriptor with the given tag in b and
// returns its payload.
func descriptor(b []byte, tag byte) ([]byte, bool) {
	for len(b) >= 2 {
		t := b[0]
		size, n := 0, 1
		for ; n <= 4 && n < len(b); n++ {
			size = size<<7 | int(b[n]&0x7f)
			if b[n]&0x80 == 0 {
				break
			}
		}
		start := n + 1
		if start > len(b) || size > len(b)-start {
			return nil, false
		}
		if t == tag {
			return b[start : start+size], true
		}
		b = b[start+size:]
	}
	return nil, false
}

func skip(b []byte, n int) []byte {
	if n > len(b) {
		return nil
	}
	return b[n:]
}
