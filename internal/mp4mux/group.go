package mp4mux

import (
	"context"
	"fmt"
	"sync"
)

// Source is a sequence of stored segments that feeds several output tracks:
// a muxed fMP4 Representation (one init with a trak per elementary stream),
// or a MPEG-TS demuxer. Every output track sees the same segment numbers, and
// one segment is read from storage once and split into one Fragment per
// track. Group turns a Source into Tracks.
//
// A Source emits only the tracks the caller asked for: an embedded audio
// track that a separate Representation replaces is never parsed, decrypted
// or demuxed.
type Source interface {
	// Specs is the first stretch's spec of every output track.
	Specs() []TrackSpec
	// Segments is the SegmentRef list of output track i. All tracks list the
	// same number of segments, and segment n is the same stored file in each.
	Segments(i int) []SegmentRef
	// Load reads segment seg once and returns one Fragment per output track,
	// in Specs order. A track the segment does not carry gets an empty
	// Fragment. With payload false only sample tables are needed and Data
	// may be nil; a Fragment's Data may be shared by the tracks of the
	// segment and is never modified by the muxer.
	Load(ctx context.Context, seg int, payload bool) ([]Fragment, error)
}

// Group returns one Track per output track of src. The tracks share a cache
// of loaded segments, so a segment that several of them read is Loaded once.
//
// The cache keeps, for every track, the segment it read last (tracks read
// their segments in increasing order), and drops the rest. It therefore never
// holds more than one segment per track, which is the memory bound a
// separate Track per stream has anyway, and a muxed pair whose A/V segment
// edges differ slightly does not read a boundary segment twice. A load for
// payload satisfies a later one without; not the other way round. Plan
// (pass 1) walks the tracks one after the other, so each of them loads every
// segment (without payload) again; WriteTo (pass 2) interleaves them and
// loads each segment once.
func Group(src Source) []Track {
	n := len(src.Specs())
	g := &group{src: src, ents: map[int]*groupEntry{}, cursor: make([]int, n)}
	tracks := make([]Track, n)
	for i := range tracks {
		g.cursor[i] = -1
		tracks[i] = &groupTrack{g: g, i: i, spec: src.Specs()[i], refs: src.Segments(i)}
	}
	return tracks
}

type groupEntry struct {
	frags   []Fragment
	payload bool
}

type group struct {
	src    Source
	mu     sync.Mutex
	ents   map[int]*groupEntry
	cursor []int // per track: the segment it read last, or -1
}

func (g *group) read(ctx context.Context, i, seg int, payload bool) (Fragment, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.ents[seg]
	if e == nil || (payload && !e.payload) {
		frags, err := g.src.Load(ctx, seg, payload)
		if err != nil {
			return Fragment{}, err
		}
		if len(frags) != len(g.cursor) {
			return Fragment{}, fmt.Errorf("mp4mux: source loaded %d fragments for %d tracks", len(frags), len(g.cursor))
		}
		e = &groupEntry{frags: frags, payload: payload}
		g.ents[seg] = e
	}
	g.cursor[i] = seg
	for s := range g.ents {
		pinned := false
		for _, c := range g.cursor {
			pinned = pinned || c == s
		}
		if !pinned {
			delete(g.ents, s)
		}
	}
	return e.frags[i], nil
}

type groupTrack struct {
	g    *group
	i    int
	spec TrackSpec
	refs []SegmentRef
}

func (t *groupTrack) Spec() TrackSpec        { return t.spec }
func (t *groupTrack) Segments() []SegmentRef { return t.refs }
func (t *groupTrack) Read(ctx context.Context, seg int, payload bool) (Fragment, error) {
	if seg < 0 || seg >= len(t.refs) {
		return Fragment{}, fmt.Errorf("mp4mux: segment %d out of range", seg)
	}
	return t.g.read(ctx, t.i, seg, payload)
}
