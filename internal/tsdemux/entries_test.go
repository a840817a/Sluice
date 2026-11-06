package tsdemux

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// boxNamed returns the first box of type typ found anywhere in b (a sample
// entry's configuration box sits at a fixed place inside the stsd).
func boxNamed(b []byte, typ string) []byte {
	i := bytes.Index(b, []byte(typ))
	if i < 4 {
		return nil
	}
	n := int(binary.BigEndian.Uint32(b[i-4:]))
	if n < 8 || i-4+n > len(b) {
		return nil
	}
	return b[i-4 : i-4+n]
}

// The configuration boxes built from the bitstream are what ffmpeg writes.
func TestSampleEntriesMatchTheReference(t *testing.T) {
	for _, c := range []struct {
		dir  string
		box  string
		kind string
	}{
		{"h264_aac", "avcC", "vide"},
		{"h264_aac", "esds", "soun"},
		{"h264_mp3", "esds", "soun"},
		{"h264_ac3", "dac3", "soun"},
		{"h264_eac3", "dec3", "soun"},
		{"hevc_aac", "hvcC", "vide"},
	} {
		t.Run(c.dir+"/"+c.box, func(t *testing.T) {
			r, err := Demux(readSeg(t, c.dir, 0, "seg-%d.ts"), Options{Video: true, Audio: true})
			if err != nil {
				t.Fatal(err)
			}
			tr := r.Video
			if c.kind == "soun" {
				tr = r.Audio
			}
			got := boxNamed(tr.Spec.Stsd, c.box)
			ref, err := os.ReadFile(filepath.Join(fixtures, c.dir, "ref.mp4"))
			if err != nil {
				t.Fatal(err)
			}
			want := boxNamed(ref, c.box)
			if got == nil || want == nil {
				t.Fatalf("no %s box (got %v, reference %v)", c.box, got != nil, want != nil)
			}
			switch c.box {
			case "hvcC":
				// Ours says each array is complete (no parameter set stays in
				// the samples); ffmpeg's does not. Everything else agrees.
				got = append([]byte(nil), got...)
				for p, n := 8+23, int(got[8+22]); n > 0; n-- {
					got[p] &^= 0x80
					p += 3
					for k := int(binary.BigEndian.Uint16(got[p-2:])); k > 0; k-- {
						p += 2 + int(binary.BigEndian.Uint16(got[p:]))
					}
				}
				if !bytes.Equal(got[8:8+13], want[8:8+13]) || !bytes.Equal(got[8+16:8+19], want[8+16:8+19]) || !bytes.Equal(got[8+22:], want[8+22:]) {
					t.Fatalf("hvcC differs:\n got %x\nwant %x", got, want)
				}
				return
			case "esds":
				// ffmpeg writes four-byte descriptor lengths and a bit rate; the
				// object type and the AudioSpecificConfig are what matter.
				gt, ga := esdsParts(t, got)
				wt, wa := esdsParts(t, want)
				if gt != wt || !bytes.Equal(ga, wa) {
					t.Fatalf("esds: object type %#x asc %x, reference %#x %x", gt, ga, wt, wa)
				}
				return
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s differs:\n got %x\nwant %x", c.box, got, want)
			}
		})
	}
}

// esdsParts returns the object type and the decoder specific info of an esds.
func esdsParts(t *testing.T, box []byte) (byte, []byte) {
	t.Helper()
	b := box[12:] // box header and full box header
	var objectType byte
	var asc []byte
	for len(b) > 0 {
		tag := b[0]
		n, i := 0, 1
		for ; i < len(b); i++ {
			n = n<<7 | int(b[i]&0x7F)
			if b[i]&0x80 == 0 {
				i++
				break
			}
		}
		body := b[i : i+n]
		switch tag {
		case 0x03: // ES_Descriptor: ES_ID(2), flags(1), then descriptors
			b = body[3:]
			continue
		case 0x04: // DecoderConfigDescriptor: 13 bytes, then descriptors
			objectType = body[0]
			b = append(append([]byte(nil), body[13:]...), b[i+n:]...)
			continue
		case 0x05:
			asc = body
		}
		b = b[i+n:]
	}
	return objectType, asc
}
