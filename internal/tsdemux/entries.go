package tsdemux

import (
	"encoding/binary"
	"fmt"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
)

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

func u16(v int) []byte { return []byte{byte(v >> 8), byte(v)} }

func stsd(entry []byte) []byte {
	return mkBox("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1}, entry)
}

// visualEntry is a VisualSampleEntry of fourcc around config boxes.
func visualEntry(fourcc string, w, h int, config []byte) []byte {
	b := make([]byte, 78)
	binary.BigEndian.PutUint16(b[6:], 1) // data_reference_index
	binary.BigEndian.PutUint16(b[24:], uint16(w))
	binary.BigEndian.PutUint16(b[26:], uint16(h))
	binary.BigEndian.PutUint32(b[28:], 0x00480000) // 72 dpi
	binary.BigEndian.PutUint32(b[32:], 0x00480000)
	binary.BigEndian.PutUint16(b[40:], 1)      // frame_count
	binary.BigEndian.PutUint16(b[74:], 0x0018) // depth
	binary.BigEndian.PutUint16(b[76:], 0xFFFF) // pre_defined
	return mkBox(fourcc, b, config)
}

// audioEntry is an AudioSampleEntry (version 0) of fourcc around config boxes.
func audioEntry(fourcc string, channels, rate int, config []byte) []byte {
	b := make([]byte, 28)
	binary.BigEndian.PutUint16(b[6:], 1) // data_reference_index
	binary.BigEndian.PutUint16(b[16:], uint16(channels))
	binary.BigEndian.PutUint16(b[18:], 16) // samplesize
	if rate <= 0xFFFF {
		binary.BigEndian.PutUint16(b[24:], uint16(rate))
	}
	return mkBox(fourcc, b, config)
}

// avcStsd builds the stsd of an H.264 track from its parameter sets.
func avcStsd(sps, pps [][]byte) ([]byte, int, int, error) {
	var s h264.SPS
	if err := s.Unmarshal(sps[0]); err != nil {
		return nil, 0, 0, fmt.Errorf("tsdemux: SPS: %w", err)
	}
	c := []byte{1, sps[0][1], sps[0][2], sps[0][3], 0xFF, 0xE0 | byte(len(sps))}
	for _, n := range sps {
		c = append(append(c, u16(len(n))...), n...)
	}
	c = append(c, byte(len(pps)))
	for _, n := range pps {
		c = append(append(c, u16(len(n))...), n...)
	}
	switch s.ProfileIdc {
	case 100, 110, 122, 144:
		c = append(c, 0xFC|byte(s.ChromaFormatIdc), 0xF8|byte(s.BitDepthLumaMinus8), 0xF8|byte(s.BitDepthChromaMinus8), 0)
	}
	w, h := s.Width(), s.Height()
	return stsd(visualEntry("avc1", w, h, mkBox("avcC", c))), w, h, nil
}

// hevcStsd builds the stsd of an H.265 track from its parameter sets.
func hevcStsd(vps, sps, pps [][]byte) ([]byte, int, int, error) {
	var s h265.SPS
	if err := s.Unmarshal(sps[0]); err != nil {
		return nil, 0, 0, fmt.Errorf("tsdemux: SPS: %w", err)
	}
	// General profile, tier and level are the 12 bytes after the three that
	// follow the two-byte NAL header; the bytes are copied as the SPS has them.
	raw := h264.EmulationPreventionRemove(sps[0])
	if len(raw) < 15 {
		return nil, 0, 0, fmt.Errorf("tsdemux: SPS too short")
	}
	ptl := raw[3:15]
	c := []byte{1}
	c = append(c, ptl...)
	c = append(c, 0xF0, 0, 0xFC, 0xFC|byte(s.ChromaFormatIdc), 0xF8|byte(s.BitDepthLumaMinus8), 0xF8|byte(s.BitDepthChromaMinus8), 0, 0)
	nested := byte(0)
	if s.TemporalIDNestingFlag {
		nested = 1
	}
	c = append(c, (byte(s.MaxSubLayersMinus1)+1)<<3|nested<<2|3)
	var arrays [][]byte
	for _, set := range []struct {
		typ   byte
		nalus [][]byte
	}{{32, vps}, {33, sps}, {34, pps}} {
		if len(set.nalus) == 0 {
			continue
		}
		a := append([]byte{0x80 | set.typ}, u16(len(set.nalus))...)
		for _, n := range set.nalus {
			a = append(append(a, u16(len(n))...), n...)
		}
		arrays = append(arrays, a)
	}
	c = append(c, byte(len(arrays)))
	for _, a := range arrays {
		c = append(c, a...)
	}
	w, h := s.Width(), s.Height()
	return stsd(visualEntry("hvc1", w, h, mkBox("hvcC", c))), w, h, nil
}

// descLen is the expandable length of an MPEG-4 descriptor.
func descLen(n int) []byte {
	if n < 0x80 {
		return []byte{byte(n)}
	}
	return []byte{0x80 | byte(n>>7), byte(n & 0x7F)}
}

func descriptor(tag byte, body []byte) []byte {
	return append(append([]byte{tag}, descLen(len(body))...), body...)
}

// esdsBox builds an esds with objectType; asc is the AudioSpecificConfig or
// nil (MP3 has none).
func esdsBox(objectType byte, asc []byte) []byte {
	dec := []byte{objectType, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if asc != nil {
		dec = append(dec, descriptor(0x05, asc)...)
	}
	es := append([]byte{0, 0, 0}, descriptor(0x04, dec)...) // ES_ID 0, no flags
	es = append(es, descriptor(0x06, []byte{0x02})...)
	return mkBox("esds", []byte{0, 0, 0, 0}, descriptor(0x03, es))
}

func aacStsd(asc []byte, channels, rate int) []byte {
	return stsd(audioEntry("mp4a", channels, rate, esdsBox(0x40, asc)))
}

func mp3Stsd(channels, rate int) []byte {
	return stsd(audioEntry("mp4a", channels, rate, esdsBox(0x6B, nil)))
}

// ac3Stsd builds the stsd of an AC-3 track from a syncframe's fields.
func ac3Stsd(fscod, bsid, bsmod, acmod uint8, lfe bool, frmsizecod uint8, channels, rate int) []byte {
	var lfeBit uint32
	if lfe {
		lfeBit = 1
	}
	v := uint32(fscod)<<22 | uint32(bsid)<<17 | uint32(bsmod)<<14 | uint32(acmod)<<11 | lfeBit<<10 | uint32(frmsizecod>>1)<<5
	return stsd(audioEntry("ac-3", channels, rate, mkBox("dac3", []byte{byte(v >> 16), byte(v >> 8), byte(v)})))
}

// bitWriter packs fields most significant bit first.
type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) put(v uint32, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[len(w.b)-1] |= byte(v>>uint(i)&1) << uint(7-w.n%8)
		w.n++
	}
}

// ec3Stsd builds the stsd of an E-AC-3 track. depSubs is the number of
// dependent substreams of the first independent one; dataRate is in kbit/s.
func ec3Stsd(fscod, bsid, acmod uint8, lfe bool, depSubs int, dataRate, channels, rate int) []byte {
	var w bitWriter
	w.put(uint32(dataRate), 13)
	w.put(0, 3) // one independent substream
	w.put(uint32(fscod), 2)
	w.put(uint32(bsid), 5)
	w.put(0, 1) // reserved
	w.put(0, 1) // asvc
	w.put(0, 3) // bsmod: main audio
	w.put(uint32(acmod), 3)
	if lfe {
		w.put(1, 1)
	} else {
		w.put(0, 1)
	}
	w.put(0, 3) // reserved
	w.put(uint32(depSubs), 4)
	if depSubs > 0 {
		w.put(0, 9) // chan_loc
	} else {
		w.put(0, 1) // reserved
	}
	return stsd(audioEntry("ec-3", channels, rate, mkBox("dec3", w.b)))
}
