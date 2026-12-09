// Command gen writes the text tracks of testdata/tracks: ffmpeg 9 and Bento4
// cannot make `wvtt` or `stpp` in fragmented MP4, so the boxes are written here.
//
//	go run ./testdata/tracks/gen -kind wvtt -label EN -iso eng -dir DIR -id 4
//	go run ./testdata/tracks/gen -kind stpp -label JA -iso jpn -xmllang ja -dir DIR -id 5
//	go run ./testdata/tracks/gen -kind vtt  -label ZH -dir DIR -id sub-zh
//
// Every track is 10 s long in 2 s segments and has one cue per second,
// k = 1..9: cue k is shown from k s to k+0.8 s and reads "<label> <k>", so the
// text on screen at 3.5 s is "EN 3". wvtt and stpp write an init segment
// (init-<id>.m4s) and five media segments (seg-<id>-<n>.m4s, n from 1), on a
// 1000 Hz timescale. vtt writes segmented WebVTT for HLS (<id>-<n>.vtt, n from
// 0, each with the X-TIMESTAMP-MAP header) and its media playlist (<id>.m3u8).
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
)

const (
	totalSec = 10
	segSec   = 2
	cueMs    = 800 // a cue is shown for this long from the start of its second
)

type cue struct {
	startMs, endMs int
	text           string
}

func main() {
	kind := flag.String("kind", "", "wvtt, stpp or vtt")
	label := flag.String("label", "", "cue text prefix, e.g. EN")
	iso := flag.String("iso", "und", "ISO 639-2 language of the track's mdhd (wvtt, stpp)")
	xmlLang := flag.String("xmllang", "en", "xml:lang of the TTML documents (stpp)")
	dir := flag.String("dir", "", "output directory (must exist)")
	id := flag.String("id", "", "name part of the output files")
	flag.Parse()
	if *label == "" || *dir == "" || *id == "" {
		log.Fatal("-label, -dir and -id are required")
	}
	var cues []cue
	for k := 1; k < totalSec; k++ {
		cues = append(cues, cue{k * 1000, k*1000 + cueMs, fmt.Sprintf("%s %d", *label, k)})
	}
	var err error
	switch *kind {
	case "wvtt":
		err = writeFMP4(*dir, *id, *iso, "text", "wvtt", cues, wvttSegment)
	case "stpp":
		err = writeFMP4(*dir, *id, *iso, "subt", "stpp", cues, func(c []cue, from, to int) ([][]byte, []int) {
			return [][]byte{ttmlDoc(*xmlLang, c, from, to)}, []int{to - from}
		})
	case "vtt":
		err = writeVTT(*dir, *id, cues)
	default:
		log.Fatalf("unknown -kind %q", *kind)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// box returns an ISO BMFF box of the given type holding the concatenated payloads.
func box(typ string, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	b := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(b, uint32(8+len(body)))
	copy(b[4:], typ)
	return append(b, body...)
}

func fullBox(typ string, version byte, flags uint32, payload ...[]byte) []byte {
	head := []byte{version, byte(flags >> 16), byte(flags >> 8), byte(flags)}
	return box(typ, append([][]byte{head}, payload...)...)
}

func u32(vs ...uint32) []byte {
	b := make([]byte, 0, 4*len(vs))
	for _, v := range vs {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}

func initSegment(iso, handler, entryType string, entry []byte) []byte {
	matrix := u32(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)
	mvhd := fullBox("mvhd", 0, 0, u32(0, 0, 1000, 0, 0x10000), []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, matrix, make([]byte, 24), u32(2))
	tkhd := fullBox("tkhd", 0, 3, u32(0, 0, 1, 0, 0), make([]byte, 8), []byte{0, 0, 0, 0, 0, 0, 0, 0}, matrix, u32(0, 0))
	lang := uint16(0)
	for _, c := range []byte(iso) {
		lang = lang<<5 | uint16(c-0x60)
	}
	mdhd := fullBox("mdhd", 0, 0, u32(0, 0, 1000, 0), []byte{byte(lang >> 8), byte(lang)}, []byte{0, 0})
	hdlr := fullBox("hdlr", 0, 0, u32(0), []byte(handler), make([]byte, 12), []byte{0})
	dinf := box("dinf", fullBox("dref", 0, 0, u32(1), fullBox("url ", 0, 1)))
	stbl := box("stbl",
		fullBox("stsd", 0, 0, u32(1), entry),
		fullBox("stts", 0, 0, u32(0)),
		fullBox("stsc", 0, 0, u32(0)),
		fullBox("stsz", 0, 0, u32(0, 0)),
		fullBox("stco", 0, 0, u32(0)))
	minf := box("minf", fullBox("sthd", 0, 0), dinf, stbl)
	trak := box("trak", tkhd, box("mdia", mdhd, hdlr, minf))
	trex := fullBox("trex", 0, 0, u32(1, 1, 0, 0, 0))
	moov := box("moov", mvhd, trak, box("mvex", trex))
	ftyp := box("ftyp", []byte("iso6"), u32(0), []byte("iso6isom"))
	return append(ftyp, moov...)
}

func sampleEntry(typ string, extra ...[]byte) []byte {
	return box(typ, append([][]byte{make([]byte, 6), {0, 1}}, extra...)...)
}

type sampler func(cues []cue, fromMs, toMs int) (samples [][]byte, durationsMs []int)

// wvttSegment makes the samples of [from, to): a vttc box holding a payl box
// for each cue, a vtte box for each stretch with none.
func wvttSegment(cues []cue, from, to int) ([][]byte, []int) {
	var samples [][]byte
	var durs []int
	at := from
	gap := func(until int) {
		if until > at {
			samples = append(samples, box("vtte"))
			durs = append(durs, until-at)
			at = until
		}
	}
	for _, c := range cues {
		if c.startMs < from || c.endMs > to {
			continue
		}
		gap(c.startMs)
		samples = append(samples, box("vttc", box("payl", []byte(c.text))))
		durs = append(durs, c.endMs-c.startMs)
		at = c.endMs
	}
	gap(to)
	return samples, durs
}

// ttmlDoc is one TTML document with the cues of [from, to), timed on the media
// timeline (not relative to the segment).
func ttmlDoc(lang string, cues []cue, from, to int) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<tt xmlns=\"http://www.w3.org/ns/ttml\" xmlns:ttp=\"http://www.w3.org/ns/ttml#parameter\" ttp:timeBase=\"media\" xml:lang=%q>\n<body><div>\n", lang)
	for _, c := range cues {
		if c.startMs >= from && c.endMs <= to {
			fmt.Fprintf(&b, "<p begin=%q end=%q>%s</p>\n", clock(c.startMs), clock(c.endMs), c.text)
		}
	}
	b.WriteString("</div></body>\n</tt>\n")
	return b.Bytes()
}

func clock(ms int) string {
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

func writeFMP4(dir, id, iso, handler, entryType string, cues []cue, mk sampler) error {
	var entry []byte
	if entryType == "wvtt" {
		entry = sampleEntry("wvtt", box("vttC", []byte("WEBVTT")))
	} else {
		entry = sampleEntry("stpp", []byte("http://www.w3.org/ns/ttml\x00\x00\x00"))
	}
	if err := os.WriteFile(filepath.Join(dir, "init-"+id+".m4s"), initSegment(iso, handler, entryType, entry), 0o644); err != nil {
		return err
	}
	for n := 1; n <= totalSec/segSec; n++ {
		from, to := (n-1)*segSec*1000, n*segSec*1000
		samples, durs := mk(cues, from, to)
		var trun bytes.Buffer
		var data []byte
		for i, s := range samples {
			trun.Write(u32(uint32(durs[i]), uint32(len(s))))
			data = append(data, s...)
		}
		tfhd := fullBox("tfhd", 0, 0x020000, u32(1))
		tfdt := fullBox("tfdt", 1, 0, binary.BigEndian.AppendUint64(nil, uint64(from)))
		build := func(dataOffset uint32) []byte {
			trunBox := fullBox("trun", 0, 0x301, u32(uint32(len(samples)), dataOffset), trun.Bytes())
			return box("moof", fullBox("mfhd", 0, 0, u32(uint32(n))), box("traf", tfhd, tfdt, trunBox))
		}
		moof := build(0)
		moof = build(uint32(len(moof) + 8))
		styp := box("styp", []byte("msdh"), u32(0), []byte("msdhmsix"))
		out := bytes.Join([][]byte{styp, moof, box("mdat", data)}, nil)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("seg-%s-%d.m4s", id, n)), out, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func writeVTT(dir, id string, cues []cue) error {
	var pl bytes.Buffer
	fmt.Fprintf(&pl, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", segSec)
	for n := 0; n < totalSec/segSec; n++ {
		from, to := n*segSec*1000, (n+1)*segSec*1000
		var b bytes.Buffer
		b.WriteString("WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:0,LOCAL:00:00:00.000\n")
		for _, c := range cues {
			if c.startMs >= from && c.endMs <= to {
				fmt.Fprintf(&b, "\n%s --> %s\n%s\n", clock(c.startMs), clock(c.endMs), c.text)
			}
		}
		name := fmt.Sprintf("%s-%d.vtt", id, n)
		if err := os.WriteFile(filepath.Join(dir, name), b.Bytes(), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(&pl, "#EXTINF:%d.000,\n%s\n", segSec, name)
	}
	pl.WriteString("#EXT-X-ENDLIST\n")
	return os.WriteFile(filepath.Join(dir, id+".m3u8"), pl.Bytes(), 0o644)
}
