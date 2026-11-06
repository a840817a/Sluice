package export

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"github.com/a840817a/sluice/internal/hlskey"
	"github.com/a840817a/sluice/internal/mp4mux"
	"github.com/a840817a/sluice/internal/tsdemux"
)

// TSSeg is one stored MPEG-TS segment of a source.
type TSSeg struct {
	Stretch int
	Path    string
	// KeyURI and IV are set when the file is HLS AES-128 ciphertext.
	KeyURI string
	IV     []byte
	// Hint is where the playlist puts the segment, in 90 kHz ticks. Only
	// differences within a stretch are used, to tell which 33-bit timestamp
	// wrap a segment is on; the media's own timestamps do the timing.
	Hint int64
}

// tsSource is an MPEG-TS Representation: each stored segment is decrypted
// in memory (AES-128, with a key the gateway already holds), demuxed, and
// its first video and first audio stream become the Fragments of the file's
// tracks. It is an mp4mux.Source, so a muxed Representation's segment is demuxed
// once for both of its tracks.
type tsSource struct {
	segs []TSSeg
	// roles are the handler types to export, in output order: "vide" and/or
	// "soun".
	roles []string
	// key returns the AES-128 key at a URI from the gateway's own store; it
	// never contacts the origin.
	key func(uri string) ([]byte, error)
	// clock is shared by every tsSource of one export, so that the tracks of
	// a stretch unwrap against one reference. Nil gives this source its own.
	clock *tsClock
}

// tsClock holds, per stretch, the raw timestamp the stretch is unwrapped
// from and the playlist position (Hint) of the segment it came from. The
// 33-bit timestamps of every Representation are placed near it, so a wrap that
// falls between the first video and the first audio sample cannot put one
// 2^33 ticks (26.5 hours) from the other.
type tsClock struct {
	mu      sync.Mutex
	anchors map[int]tsAnchor
}

type tsAnchor struct{ raw, hint int64 }

func (c *tsClock) get(stretch int) (tsAnchor, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a, ok := c.anchors[stretch]
	return a, ok
}

// setIfAbsent stores a and returns it, or returns the anchor already stored.
func (c *tsClock) setIfAbsent(stretch int, a tsAnchor) (tsAnchor, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.anchors[stretch]; ok {
		return old, false
	}
	if c.anchors == nil {
		c.anchors = map[int]tsAnchor{}
	}
	c.anchors[stretch] = a
	return a, true
}

func (s *tsSource) Open(readFile func(string) ([]byte, error)) ([]mp4mux.Track, error) {
	clock := s.clock
	if clock == nil {
		clock = &tsClock{}
	}
	m := &tsMux{s: s, read: readFile, clock: clock}
	if err := m.init(); err != nil {
		return nil, err
	}
	return mp4mux.Group(m), nil
}

type tsMux struct {
	s    *tsSource
	read func(string) ([]byte, error)

	specs []mp4mux.TrackSpec // by role
	refs  []mp4mux.SegmentRef
	// first[i] is the index of the first segment of segment i's stretch.
	first []int

	clock *tsClock
}

func (m *tsMux) wants(role string) bool {
	for _, r := range m.s.roles {
		if r == role {
			return true
		}
	}
	return false
}

// segmentBytes reads and, when needed, decrypts segment seg. The buffer is
// the caller's.
func (m *tsMux) segmentBytes(seg int) ([]byte, error) {
	g := m.s.segs[seg]
	data, err := m.read(g.Path)
	if err != nil {
		return nil, err
	}
	if g.KeyURI == "" {
		return data, nil
	}
	if m.s.key == nil {
		return nil, missingKey(g.KeyURI)
	}
	key, err := m.s.key(g.KeyURI)
	if err != nil {
		return nil, missingKey(g.KeyURI)
	}
	plain, err := hlskey.Decrypt(data, key, g.IV)
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", filepath.Base(g.Path), err)
	}
	return plain, nil
}

func missingKey(uri string) error {
	return &FailError{Failure{Code: CodeMissingKey, Detail: "the gateway holds no AES-128 key " + hlskey.KeyID(uri)}}
}

// demux demuxes segment seg. It places the segment's timestamps near the
// anchor of its stretch, finding the anchor first when it is not known.
func (m *tsMux) demux(seg int, payload bool) (*tsdemux.Result, error) {
	st := m.s.segs[seg].Stretch
	anchor, ok := m.clock.get(st)
	o := tsdemux.Options{Video: m.wants("vide"), Audio: m.wants("soun"), Payload: payload}
	if !ok {
		first := m.first[seg]
		data, err := m.segmentBytes(first)
		if err != nil {
			return nil, err
		}
		po := o
		po.Payload = payload && first == seg
		res, err := tsdemux.Demux(data, po)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(m.s.segs[first].Path), err)
		}
		var won bool
		anchor, won = m.clock.setIfAbsent(st, tsAnchor{raw: res.Anchor, hint: m.s.segs[first].Hint})
		if won && first == seg {
			return res, nil
		}
	}
	// The unwrapped clock starts at the anchor and advances with the
	// playlist's own sense of time, which is only used to pick the wrap.
	o.HasRef = true
	o.Ref = anchor.raw + m.s.segs[seg].Hint - anchor.hint
	data, err := m.segmentBytes(seg)
	if err != nil {
		return nil, err
	}
	res, err := tsdemux.Demux(data, o)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(m.s.segs[seg].Path), err)
	}
	return res, nil
}

// init fixes the specs from the first segments that carry each stream, and
// builds the segment list.
func (m *tsMux) init() error {
	if len(m.s.segs) == 0 {
		return errors.New("tsdemux: no segments")
	}
	m.first = make([]int, len(m.s.segs))
	for i := range m.first {
		m.first[i] = i
		if i > 0 && m.s.segs[i-1].Stretch == m.s.segs[i].Stretch {
			m.first[i] = m.first[i-1]
		}
	}
	m.specs = make([]mp4mux.TrackSpec, len(m.s.roles))
	found := make([]bool, len(m.s.roles))
	left := len(found)
	for seg := 0; seg < len(m.s.segs) && left > 0; seg++ {
		res, err := m.demux(seg, false)
		if err != nil {
			return err
		}
		if res.SampleAES {
			return &FailError{Failure{Code: CodeTSSampleAES, Detail: "the segments are SAMPLE-AES encrypted"}}
		}
		for i, role := range m.s.roles {
			if found[i] {
				continue
			}
			tr, err := pick(res, role)
			if err != nil {
				return err
			}
			if tr != nil && tr.Spec != nil {
				m.specs[i], found[i] = *tr.Spec, true
				left--
			}
		}
	}
	if left > 0 {
		return &FailError{Failure{Code: CodeUnsupportedCodec, Detail: "no segment carries the stream's parameter sets"}}
	}
	m.refs = make([]mp4mux.SegmentRef, len(m.s.segs))
	for i, g := range m.s.segs {
		m.refs[i] = mp4mux.SegmentRef{Stretch: g.Stretch}
	}
	return nil
}

// pick returns the track of res with the given role, or an error when the
// stream is unsupported.
func pick(res *tsdemux.Result, role string) (*tsdemux.Track, error) {
	var tr *tsdemux.Track
	var uerr error
	if role == "vide" {
		tr, uerr = res.Video, res.VideoErr
	} else {
		tr, uerr = res.Audio, res.AudioErr
	}
	var ue *tsdemux.UnsupportedError
	if errors.As(uerr, &ue) {
		return nil, &FailError{Failure{Code: CodeUnsupportedCodec, Detail: ue.Error()}}
	}
	return tr, nil
}

func (m *tsMux) Specs() []mp4mux.TrackSpec { return m.specs }

func (m *tsMux) Segments(int) []mp4mux.SegmentRef { return m.refs }

func (m *tsMux) Load(ctx context.Context, seg int, payload bool) ([]mp4mux.Fragment, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res, err := m.demux(seg, payload)
	if err != nil {
		return nil, err
	}
	if res.SampleAES {
		return nil, &FailError{Failure{Code: CodeTSSampleAES, Detail: "the segments are SAMPLE-AES encrypted"}}
	}
	out := make([]mp4mux.Fragment, len(m.s.roles))
	for i, role := range m.s.roles {
		tr, err := pick(res, role)
		if err != nil {
			return nil, err
		}
		if tr == nil {
			continue // this segment carries none of that stream
		}
		if tr.Spec != nil && !bytes.Equal(tr.Spec.Stsd, m.specs[i].Stsd) {
			return nil, &mp4mux.Error{Code: mp4mux.CodeCodecParamsDiffer,
				Detail: fmt.Sprintf("segment %s changes the %s codec parameters", filepath.Base(m.s.segs[seg].Path), map[string]string{"vide": "video", "soun": "audio"}[role])}
		}
		out[i] = tr.Frag
	}
	return out, nil
}
