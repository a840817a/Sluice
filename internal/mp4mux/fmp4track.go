package mp4mux

import (
	"bytes"
	"context"
	"fmt"
)

// FMP4Segment is one media segment of an FMP4Track.
type FMP4Segment struct {
	// Stretch is the Period or discontinuity seam the segment belongs to.
	Stretch int
	// Init, when it differs from the init in force, is a new init segment
	// that applies from this segment on.
	Init []byte
	// Load returns the segment's bytes. It is called once per pass.
	Load func(ctx context.Context) ([]byte, error)
}

// FMP4Track is a Track over fragmented MP4 segments from caller-supplied
// loaders. A caller that decrypts or otherwise transforms segments does it
// inside Load.
type FMP4Track struct {
	inits  []*Init
	initOf []int
	refs   []SegmentRef
	segs   []FMP4Segment
}

// NewFMP4Track parses init and every segment-level init.
func NewFMP4Track(init []byte, segs []FMP4Segment) (*FMP4Track, error) {
	first, err := ParseInit(init)
	if err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	t := &FMP4Track{inits: []*Init{first}, segs: segs}
	cur, prev := 0, init
	for i, s := range segs {
		var ref SegmentRef
		ref.Stretch = s.Stretch
		if s.Init != nil && !bytes.Equal(s.Init, prev) {
			in, err := ParseInit(s.Init)
			if err != nil {
				return nil, fmt.Errorf("segment %d init: %w", i, err)
			}
			t.inits = append(t.inits, in)
			cur, prev = len(t.inits)-1, s.Init
			ref.Spec = &in.Spec
		}
		t.initOf = append(t.initOf, cur)
		t.refs = append(t.refs, ref)
	}
	return t, nil
}

func (t *FMP4Track) Spec() TrackSpec { return t.inits[0].Spec }

func (t *FMP4Track) Segments() []SegmentRef { return t.refs }

func (t *FMP4Track) Read(ctx context.Context, seg int, payload bool) (Fragment, error) {
	data, err := t.segs[seg].Load(ctx)
	if err != nil {
		return Fragment{}, err
	}
	return ParseFragment(data, t.inits[t.initOf[seg]], payload)
}

// Bytes returns a loader for in-memory segment bytes.
func Bytes(b []byte) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return b, nil }
}
