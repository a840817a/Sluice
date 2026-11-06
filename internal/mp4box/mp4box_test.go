package mp4box

import (
	"bytes"
	"errors"
	"testing"
)

func TestMakeParseRoundTrip(t *testing.T) {
	inner := Make("trak", []byte{1, 2, 3})
	moov := Make("moov", []byte{0, 0, 0, 0}, inner)
	data := append(Make("ftyp", []byte("isom")), moov...)
	top, err := Parse(data, 0, len(data))
	if err != nil || len(top) != 2 || top[0].Type != "ftyp" || top[1].Type != "moov" {
		t.Fatalf("top = %+v %v", top, err)
	}
	kids, err := Children(data, top[1], 4)
	if err != nil || len(kids) != 1 || kids[0].Type != "trak" {
		t.Fatalf("children = %+v %v", kids, err)
	}
	if b, ok := Child(kids, "trak"); !ok || !bytes.Equal(data[b.Body:b.End], []byte{1, 2, 3}) {
		t.Fatalf("child = %+v %v", b, ok)
	}
	if _, ok := Child(kids, "mdat"); ok {
		t.Fatal("found a box that is not there")
	}
	if _, err := Children(data, top[0], 99); !errors.Is(err, ErrMalformed) {
		t.Fatalf("a skip past the body: %v", err)
	}
}

func TestParseKeepsWhatPrecedesAMalformedBox(t *testing.T) {
	data := append(Make("ftyp", []byte("isom")), 0, 0, 0, 99, 'm', 'o', 'o', 'v') // claims 99 bytes
	top, err := Parse(data, 0, len(data))
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v", err)
	}
	if len(top) != 1 || top[0].Type != "ftyp" {
		t.Fatalf("top = %+v", top)
	}
}

func TestParseLargesizeUUIDAndSizeZero(t *testing.T) {
	large := append([]byte{0, 0, 0, 1, 'f', 'r', 'e', 'e', 0, 0, 0, 0, 0, 0, 0, 20}, 1, 2, 3, 4)
	uuid := append([]byte{0, 0, 0, 30, 'u', 'u', 'i', 'd'}, bytes.Repeat([]byte{7}, 16)...)
	uuid = append(uuid, 5, 6, 7, 8, 9, 10)
	last := []byte{0, 0, 0, 0, 'm', 'd', 'a', 't', 1, 2}
	data := append(append(append([]byte{}, large...), uuid...), last...)
	top, err := Parse(data, 0, len(data))
	if err != nil || len(top) != 3 {
		t.Fatalf("top = %+v %v", top, err)
	}
	if top[0].Body != 16 || top[0].End != 20 {
		t.Fatalf("largesize = %+v", top[0])
	}
	if top[1].Body != top[1].Start+24 || top[1].Usertype(data) != [16]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7} {
		t.Fatalf("uuid = %+v", top[1])
	}
	if top[2].End != len(data) {
		t.Fatalf("size 0 must run to the end: %+v", top[2])
	}
}

func TestReaderRecordsTheFirstOverrun(t *testing.T) {
	r := NewReader([]byte{1, 0, 2, 0, 0, 0, 3}, 0, 7)
	if r.U8() != 1 || r.U16() != 2 || r.U32() != 3 || r.Err != nil {
		t.Fatalf("reads: %v", r.Err)
	}
	if r.U64() != 0 || !errors.Is(r.Err, ErrMalformed) {
		t.Fatalf("overrun: %v", r.Err)
	}
	if r.Take(0) != nil {
		t.Fatal("a failed reader must keep failing")
	}
}
