package tsdemux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/asticode/go-astits"
)

const (
	packetSize = 188
	syncByte   = 0x47
	nullPID    = 0x1FFF
)

// Stream types of the programme map table that matter here.
const (
	typeMPEG1Video  = 0x01
	typeMPEG2Video  = 0x02
	typeMPEG1Audio  = 0x03
	typeMPEG2Audio  = 0x04
	typePrivate     = 0x06
	typeMPEG4Video  = 0x10
	typeAAC         = 0x0F
	typeAACLATM     = 0x11
	typeH264        = 0x1B
	typeH265        = 0x24
	typeAC3         = 0x81
	typeDTS         = 0x82
	typeTrueHD      = 0x83
	typeDTSHD       = 0x85
	typeDTSHDMA     = 0x86
	typeEAC3        = 0x87
	typeDTSHD2      = 0x8A
	typeVC1         = 0xEA
	typeCAVS        = 0x42
	typeSampleAVC   = 0xDB // SAMPLE-AES encrypted H.264
	typeSampleAAC   = 0xCF // SAMPLE-AES encrypted ADTS AAC
	typeSampleAC3   = 0xC1 // SAMPLE-AES encrypted AC-3
	typeSampleEAC3  = 0xC2 // SAMPLE-AES encrypted E-AC-3
	descDVBAC3      = 0x6A
	descDVBEAC3     = 0x7A
	descDVBDTS      = 0x7B
	descDVBAAC      = 0x7C
	descRegistation = 0x05
)

// elementary is one stream of the programme map.
type elementary struct {
	pid  uint16
	typ  uint8
	kind string // "vide", "soun" or "" for streams that are neither
	// name is the codec's name when it is one of ours (codec label) or the
	// name to report when it is not (unsupported).
	codec       string
	unsupported string
	lang        string
	sampleAES   bool
}

// pmtInfo is the first programme map of a segment.
type pmtInfo struct {
	pid     uint16 // the PID the PMT was carried on
	program uint16
	pcr     uint16
	streams []elementary
}

// readPMT returns the first programme map table of data.
func readPMT(data []byte) (*pmtInfo, error) {
	dmx := astits.NewDemuxer(context.Background(), bytes.NewReader(data), astits.DemuxerOptPacketSize(packetSize))
	for {
		d, err := dmx.NextData()
		if err != nil {
			if errors.Is(err, astits.ErrNoMorePackets) || errors.Is(err, io.EOF) {
				return nil, errors.New("tsdemux: no programme map table")
			}
			continue // a damaged packet; the next PMT repeat may be intact
		}
		if d.PMT == nil {
			continue
		}
		info := &pmtInfo{pid: d.PID, program: d.PMT.ProgramNumber, pcr: d.PMT.PCRPID}
		for _, es := range d.PMT.ElementaryStreams {
			info.streams = append(info.streams, classify(es))
		}
		return info, nil
	}
}

// classify names what an elementary stream is.
func classify(es *astits.PMTElementaryStream) elementary {
	e := elementary{pid: es.ElementaryPID, typ: uint8(es.StreamType)}
	hasDesc := func(tag uint8) bool {
		for _, d := range es.ElementaryStreamDescriptors {
			if d.Tag == tag {
				return true
			}
		}
		return false
	}
	for _, d := range es.ElementaryStreamDescriptors {
		if d.Tag == astits.DescriptorTagISO639LanguageAndAudioType && d.ISO639LanguageAndAudioType != nil &&
			len(d.ISO639LanguageAndAudioType.Language) >= 3 {
			e.lang = string(d.ISO639LanguageAndAudioType.Language[:3])
			break
		}
	}
	switch e.typ {
	case typeH264:
		e.kind, e.codec = "vide", CodecH264
	case typeH265:
		e.kind, e.codec = "vide", CodecH265
	case typeMPEG1Video:
		e.kind, e.unsupported = "vide", "mpeg1video"
	case typeMPEG2Video:
		e.kind, e.unsupported = "vide", "mpeg2video"
	case typeMPEG4Video:
		e.kind, e.unsupported = "vide", "mpeg4video"
	case typeVC1:
		e.kind, e.unsupported = "vide", "vc1"
	case typeCAVS:
		e.kind, e.unsupported = "vide", "cavs"
	case typeAAC:
		e.kind, e.codec = "soun", CodecAAC
	case typeMPEG1Audio, typeMPEG2Audio:
		e.kind, e.codec = "soun", CodecMP3 // layer II is told apart from the first frame
	case typeAC3:
		e.kind, e.codec = "soun", CodecAC3
	case typeEAC3:
		e.kind, e.codec = "soun", CodecEAC3
	case typeAACLATM:
		e.kind, e.unsupported = "soun", "aac-latm"
	case typeDTS, typeDTSHD, typeDTSHDMA, typeDTSHD2:
		e.kind, e.unsupported = "soun", "dts"
	case typeTrueHD:
		e.kind, e.unsupported = "soun", "truehd"
	case typePrivate:
		switch {
		case hasDesc(descDVBAC3):
			e.kind, e.unsupported = "soun", "ac-3 in a private stream (DVB)"
		case hasDesc(descDVBEAC3):
			e.kind, e.unsupported = "soun", "e-ac-3 in a private stream (DVB)"
		case hasDesc(descDVBDTS):
			e.kind, e.unsupported = "soun", "dts"
		case hasDesc(descDVBAAC):
			e.kind, e.unsupported = "soun", "aac in a private stream (DVB)"
		}
	case typeSampleAVC:
		e.kind, e.sampleAES = "vide", true
	case typeSampleAAC, typeSampleAC3, typeSampleEAC3:
		e.kind, e.sampleAES = "soun", true
	}
	return e
}

// scanPackets reports which PIDs carry payload in data.
func scanPackets(data []byte) map[uint16]bool {
	has := map[uint16]bool{}
	for off := 0; off+packetSize <= len(data); off += packetSize {
		p := data[off : off+packetSize]
		if p[0] != syncByte || p[3]&0x10 == 0 {
			continue
		}
		has[uint16(p[1]&0x1F)<<8|uint16(p[2])] = true
	}
	return has
}

// keepOnly rewrites data in place so that its programme map lists only the
// streams in keep, and every other stream's packets become null packets.
// The demuxer then sees only what is wanted, and a stream the PMT declares
// but the segment never carries cannot stall it. A PMT carried in several
// packets becomes one packet.
func keepOnly(data []byte, info *pmtInfo, keep []elementary) {
	section := buildPMT(info, keep)
	kept := map[uint16]bool{0: true, info.pid: true}
	for _, e := range keep {
		kept[e.pid] = true
	}
	var cc byte
	for off := 0; off+packetSize <= len(data); off += packetSize {
		p := data[off : off+packetSize]
		if p[0] != syncByte {
			continue
		}
		pid := uint16(p[1]&0x1F)<<8 | uint16(p[2])
		switch {
		case pid == info.pid:
			if p[1]&0x40 != 0 { // payload unit start: the section begins here
				p[3] = 0x10 | cc&0x0F
				cc++
				p[4] = 0 // pointer_field
				n := copy(p[5:], section)
				for i := 5 + n; i < packetSize; i++ {
					p[i] = 0xFF
				}
			} else {
				nullPacket(p)
			}
		case !kept[pid]:
			nullPacket(p)
		}
	}
}

func nullPacket(p []byte) {
	p[1], p[2], p[3] = 0x1F, 0xFF, 0x10
}

// buildPMT builds a programme map section (table id to CRC) of keep.
func buildPMT(info *pmtInfo, keep []elementary) []byte {
	body := []byte{
		byte(info.program >> 8), byte(info.program),
		0xC1, // reserved, version 0, current
		0, 0, // section_number, last_section_number
		0xE0 | byte(info.pcr>>8), byte(info.pcr),
		0xF0, 0, // program_info_length 0
	}
	for _, e := range keep {
		body = append(body, e.typ, 0xE0|byte(e.pid>>8), byte(e.pid), 0xF0, 0)
	}
	length := len(body) + 4 // plus the CRC
	sec := []byte{0x02, 0xB0 | byte(length>>8), byte(length)}
	sec = append(sec, body...)
	crc := crc32MPEG(sec)
	return append(sec, byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc))
}

var crcTable = func() (t [256]uint32) {
	for i := range t {
		c := uint32(i) << 24
		for range 8 {
			if c&0x80000000 != 0 {
				c = c<<1 ^ 0x04C11DB7
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return
}()

func crc32MPEG(b []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, x := range b {
		crc = crc<<8 ^ crcTable[byte(crc>>24)^x]
	}
	return crc
}

func (e elementary) String() string {
	return fmt.Sprintf("pid %d type 0x%02x", e.pid, e.typ)
}
