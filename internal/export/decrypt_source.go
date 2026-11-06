package export

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/mp4mux"
)

// decryptSource is a DASH Representation whose stored init or segments are
// still CENC/CBCS ciphertext (keys added after the asset went VOD, which
// ADR-0010 does not convert). Each init is rewritten as a clear one before
// the muxer parses it, and each segment is decrypted in memory as it is
// loaded. Nothing is written back and no key leaves the process.
//
// Clear inits and clear segments pass through, so a Representation whose
// Periods differ in protection works too.
type decryptSource struct {
	init  []byte
	segs  []FMP4Seg
	roles []string // as fmp4Source's
	keys  cenc.KeyLookup
}

// initDecoder is what one init segment says about decrypting its segments.
// A muxed init has at most one encrypted trak (Inspect refuses more, as the
// channel's own decryption does); the segment is decrypted whole, so the
// clear traks beside it pass through.
type initDecoder struct {
	clear []byte
	prot  *cenc.TrackProtection // nil: the init is clear
}

func newInitDecoder(raw []byte) (initDecoder, error) {
	tps, err := cenc.ReadInitProtection(raw)
	if err != nil {
		return initDecoder{}, err
	}
	clear, err := cenc.ClearInit(raw)
	if err != nil {
		return initDecoder{}, err
	}
	d := initDecoder{clear: clear}
	if len(tps) > 0 {
		d.prot = &tps[0]
	}
	return d, nil
}

func (s *decryptSource) Open(readFile func(string) ([]byte, error)) ([]mp4mux.Track, error) {
	decoders := map[string]initDecoder{}
	decoder := func(raw []byte) (initDecoder, error) {
		if d, ok := decoders[string(raw)]; ok {
			return d, nil
		}
		d, err := newInitDecoder(raw)
		if err != nil {
			return d, err
		}
		decoders[string(raw)] = d
		return d, nil
	}
	keys := s.keys
	if keys == nil {
		keys = func(cenc.KID) ([16]byte, bool) { return [16]byte{}, false }
	}
	cur, err := decoder(s.init)
	if err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	first := cur.clear
	ms := make([]mp4mux.FMP4Segment, len(s.segs))
	for i, g := range s.segs {
		var segInit []byte
		if g.Init != nil {
			if cur, err = decoder(g.Init); err != nil {
				return nil, fmt.Errorf("segment %d init: %w", i, err)
			}
			segInit = cur.clear
		}
		path, prot := g.Path, cur.prot
		ms[i] = mp4mux.FMP4Segment{
			Stretch: g.Stretch,
			Init:    segInit,
			Load: func(ctx context.Context, payload bool) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				data, err := readFile(path)
				if err != nil {
					return nil, err
				}
				if payload && prot != nil {
					if err := cenc.DecryptSegment(data, *prot, keys); err != nil {
						return nil, fmt.Errorf("decrypt %s: %w", filepath.Base(path), err)
					}
				}
				return data, nil
			},
		}
	}
	return mp4mux.NewFMP4Tracks(first, ms, s.roles)
}
