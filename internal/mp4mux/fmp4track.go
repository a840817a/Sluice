package mp4mux

import (
	"bytes"
	"context"
	"fmt"
)

// FMP4Segment is one media segment of an fMP4 Representation.
type FMP4Segment struct {
	// Stretch is the Period or discontinuity seam the segment belongs to.
	Stretch int
	// Init, when it differs from the init in force, is a new init segment
	// that applies from this segment on.
	Init []byte
	// Load returns the segment's bytes; the muxer neither keeps nor changes
	// them after the segment's tracks have been read. payload is false in
	// pass 1, which reads only boxes, and true in pass 2, which needs the
	// sample bytes: a loader that decrypts has no use for pass 1. It is
	// called once per pass for every track set that shares the segment.
	Load func(ctx context.Context, payload bool) ([]byte, error)
}

// fmp4Source is a Source over fragmented MP4 segments whose init may carry
// several traks. roles names the tracks to emit by handler type.
type fmp4Source struct {
	roles  []string
	inits  [][]*Init // per distinct init: the picked Init of every role
	initOf []int
	refs   [][]SegmentRef // [role][segment]
	segs   []FMP4Segment
}

// pick returns the Init of every role in the init: the first trak with the
// role's handler, and for a repeated role the next one. A role the init
// lacks is a codec_params_differ error.
func pick(data []byte, roles []string) ([]*Init, error) {
	all, err := ParseInits(data)
	if err != nil {
		return nil, err
	}
	out := make([]*Init, len(roles))
	for r, role := range roles {
		nth := 0
		for _, prev := range roles[:r] {
			if prev == role {
				nth++
			}
		}
		for _, in := range all {
			if in.Spec.Handler != role {
				continue
			}
			if nth == 0 {
				out[r] = in
				break
			}
			nth--
		}
		if out[r] == nil {
			return nil, newError(CodeCodecParamsDiffer, "init has no %q track (it has %d tracks)", role, len(all))
		}
	}
	return out, nil
}

func newFMP4Source(init []byte, segs []FMP4Segment, roles []string) (*fmp4Source, error) {
	first, err := pick(init, roles)
	if err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	s := &fmp4Source{roles: roles, inits: [][]*Init{first}, segs: segs, refs: make([][]SegmentRef, len(roles))}
	cur, prev := 0, init
	for i, sg := range segs {
		var spec []*TrackSpec
		if sg.Init != nil && !bytes.Equal(sg.Init, prev) {
			ins, err := pick(sg.Init, roles)
			if err != nil {
				return nil, fmt.Errorf("segment %d init: %w", i, err)
			}
			s.inits = append(s.inits, ins)
			cur, prev = len(s.inits)-1, sg.Init
			spec = make([]*TrackSpec, len(roles))
			for r := range roles {
				spec[r] = &ins[r].Spec
			}
		}
		s.initOf = append(s.initOf, cur)
		for r := range roles {
			ref := SegmentRef{Stretch: sg.Stretch}
			if spec != nil {
				ref.Spec = spec[r]
			}
			s.refs[r] = append(s.refs[r], ref)
		}
	}
	return s, nil
}

// CheckInits reports, from the inits alone, every refusal Plan would make
// about the inits of the tracks NewFMP4Tracks(init, segs, roles) returns:
// a role that init, or a later init, lacks; a later init whose sample
// entries cannot share the first one's stsd; and a later init that changes
// the timescale or the edit list inside a stretch. Those refusals are
// *Error values with CodeCodecParamsDiffer; an init that cannot be parsed
// is malformed. It reads only the Stretch and Init of each segment and
// never calls Load. Nil segs checks only that init has every role.
func CheckInits(init []byte, segs []FMP4Segment, roles []string) error {
	src, err := newFMP4Source(init, segs, roles)
	if err != nil {
		return err
	}
	for r, role := range roles {
		first := &src.inits[0][r].Spec
		cur := first
		refs := src.refs[r]
		for pos := range refs {
			if cur, err = nextSpec(first, cur, refs, pos); err != nil {
				return fmt.Errorf("%s track: segment %d: %w", role, pos, err)
			}
		}
	}
	return nil
}

func (s *fmp4Source) Specs() []TrackSpec {
	out := make([]TrackSpec, len(s.roles))
	for r := range out {
		out[r] = s.inits[0][r].Spec
	}
	return out
}

func (s *fmp4Source) Segments(i int) []SegmentRef { return s.refs[i] }

func (s *fmp4Source) Load(ctx context.Context, seg int, payload bool) ([]Fragment, error) {
	data, err := s.segs[seg].Load(ctx, payload)
	if err != nil {
		return nil, err
	}
	ins := s.inits[s.initOf[seg]]
	out := make([]Fragment, len(ins))
	for r, in := range ins {
		if out[r], err = parseFragment(data, in, payload); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// NewFMP4Tracks returns one Track per handler type in roles ("vide", "soun",
// ...), in that order, for a Representation whose inits may carry several
// traks (muxed audio and video). Each role takes the first trak of its
// handler in every init (a repeated role takes the next one); traks of other
// handlers are ignored. An init that lacks a role is an error. The tracks
// share a Group's cache, so a segment is loaded once for all of them.
func NewFMP4Tracks(init []byte, segs []FMP4Segment, roles []string) ([]Track, error) {
	src, err := newFMP4Source(init, segs, roles)
	if err != nil {
		return nil, err
	}
	return Group(src), nil
}
