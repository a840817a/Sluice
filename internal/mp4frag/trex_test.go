package mp4frag

import (
	"encoding/binary"
	"errors"
	"maps"
	"testing"

	"github.com/a840817a/sluice/internal/mp4box"
)

func trexBox(id uint32, t Trex) []byte {
	b := make([]byte, 24) // version and flags, then the five fields
	for i, v := range []uint32{id, t.SampleDescriptionIndex, t.Duration, t.Size, t.Flags} {
		binary.BigEndian.PutUint32(b[4+4*i:], v)
	}
	return mp4box.Make("trex", b)
}

// Every track's mvex defaults are read, by track ID; an init without mvex
// has none, and one that is not an init is malformed.
func TestReadTrex(t *testing.T) {
	video := Trex{SampleDescriptionIndex: 1, Duration: 3000, Size: 0, Flags: 0x01010000}
	audio := Trex{SampleDescriptionIndex: 1, Duration: 1024, Size: 371}
	trak := mp4box.Make("trak")
	for _, tc := range []struct {
		name string
		init []byte
		want map[uint32]Trex
		bad  bool
	}{
		{"two tracks", mp4box.Make("moov", trak, trak, mp4box.Make("mvex", trexBox(1, video), trexBox(2, audio))),
			map[uint32]Trex{1: video, 2: audio}, false},
		{"no mvex", mp4box.Make("moov", trak), map[uint32]Trex{}, false},
		{"no moov", mp4box.Make("moof"), nil, true},
		{"trex too short", mp4box.Make("moov", mp4box.Make("mvex", mp4box.Make("trex", make([]byte, 12)))), nil, true},
	} {
		got, err := ReadTrex(tc.init)
		if tc.bad {
			if !errors.Is(err, mp4box.ErrMalformed) {
				t.Errorf("%s: err = %v, want ErrMalformed", tc.name, err)
			}
			continue
		}
		if err != nil || !maps.Equal(got, tc.want) {
			t.Errorf("%s: ReadTrex = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}
