package mp4mux

import (
	"bytes"
	"encoding/binary"
)

// entry is one sample entry of an stsd.
type entry struct {
	fourcc string
	raw    []byte // the whole entry box
	body   []byte // after the box header
}

// stsdEntries splits a complete stsd box into its sample entries.
func stsdEntries(stsd []byte) ([]entry, error) {
	top, err := parseBoxes(stsd, 0, len(stsd))
	if err != nil || len(top) != 1 || top[0].Type != "stsd" || top[0].End-top[0].Body < 8 {
		return nil, malformed("stsd is not one stsd box")
	}
	b := top[0]
	n := binary.BigEndian.Uint32(stsd[b.Body+4:])
	list, err := parseBoxes(stsd, b.Body+8, b.End)
	if err != nil {
		return nil, err
	}
	if uint32(len(list)) != n || n == 0 {
		return nil, malformed("stsd declares %d entries, holds %d", n, len(list))
	}
	out := make([]entry, len(list))
	for i, e := range list {
		out[i] = entry{fourcc: e.Type, raw: stsd[e.Start:e.End], body: stsd[e.Body:e.End]}
	}
	return out, nil
}

// SampleEntry is the fourcc of the first sample entry in s.Stsd ("avc1",
// "mp4a", "encv", ...), or "" when Stsd does not parse.
func (s TrackSpec) SampleEntry() string {
	ents, err := stsdEntries(s.Stsd)
	if err != nil {
		return ""
	}
	return ents[0].fourcc
}

// visualFixed and the audio sizes are the fixed fields before an entry's
// child boxes.
const visualFixed = 78

func audioFixed(body []byte) int {
	if len(body) < 10 {
		return len(body)
	}
	switch binary.BigEndian.Uint16(body[8:]) {
	case 1:
		return 44
	case 2:
		return 64
	}
	return 28
}

// fingerprint is what must match between stretches: the fourcc, the picture
// size or the audio rate and channels, and the codec configuration children
// (avcC, hvcC, esds, dac3, dec3, ...). btrt is only a hint and is ignored.
func (e entry) fingerprint(handler string) ([]byte, error) {
	var fixed int
	var key []byte
	switch handler {
	case "vide":
		fixed = visualFixed
		if len(e.body) < fixed {
			return nil, malformed("short %s entry", e.fourcc)
		}
		key = e.body[24:28] // width, height
	case "soun":
		fixed = audioFixed(e.body)
		if len(e.body) < fixed {
			return nil, malformed("short %s entry", e.fourcc)
		}
		key = append(append([]byte(nil), e.body[16:18]...), e.body[24:28]...) // channels, rate
	default:
		fixed = len(e.body)
	}
	kids, err := parseBoxes(e.body, fixed, len(e.body))
	if err != nil {
		return nil, err
	}
	out := append([]byte(e.fourcc), key...)
	for _, k := range kids {
		if k.Type == "btrt" {
			continue
		}
		out = append(out, e.body[k.Start:k.End]...)
	}
	return out, nil
}

// compatible reports a codec_params_differ error when later cannot share
// first's stsd.
func compatible(first, later *TrackSpec) error {
	if first.Handler != later.Handler {
		return newError(CodeCodecParamsDiffer, "handler %q becomes %q", first.Handler, later.Handler)
	}
	a, err := stsdEntries(first.Stsd)
	if err != nil {
		return err
	}
	b, err := stsdEntries(later.Stsd)
	if err != nil {
		return err
	}
	if len(a) != len(b) {
		return newError(CodeCodecParamsDiffer, "%d sample entries become %d", len(a), len(b))
	}
	for i := range a {
		fa, err := a[i].fingerprint(first.Handler)
		if err != nil {
			return err
		}
		fb, err := b[i].fingerprint(first.Handler)
		if err != nil {
			return err
		}
		if !bytes.Equal(fa, fb) {
			return newError(CodeCodecParamsDiffer, "sample entry %d (%s) differs from %s", i+1, a[i].fourcc, b[i].fourcc)
		}
	}
	return nil
}

// codecBrand is the ftyp brand a sample entry asks for, or "".
func codecBrand(fourcc string) string {
	switch fourcc {
	case "avc1", "avc3":
		return "avc1"
	case "hvc1", "hev1":
		return "hvc1"
	case "av01":
		return "av01"
	case "mp4v":
		return "mp42"
	}
	return ""
}
