package export

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/mp4mux"
)

// fmp4Seg is one stored fMP4 media segment of a source.
type fmp4Seg struct {
	stretch int
	// init is the init segment that applies from this segment on.
	init *initInfo
	path string
}

// fmp4Source is a DASH Representation read from files. An init that is still
// CENC/CBCS ciphertext (keys added after the asset went VOD, which ADR-0010
// does not convert) is handed to the muxer in its clear form, and the
// segments that follow it are decrypted in memory as they are loaded. Nothing
// is written back and no key leaves the process.
//
// Clear inits and clear segments pass through, so a Representation whose
// Periods differ in protection works too. A muxed init has at most one
// encrypted trak (Inspect refuses more, as the channel's own decryption
// does); the segment is decrypted whole, so the clear traks beside it pass
// through.
type fmp4Source struct {
	first *initInfo
	segs  []fmp4Seg
	// roles are the handler types of the traks to export, in output order:
	// "vide", then "soun" for the embedded audio of a muxed Representation.
	roles []string
	keys  cenc.KeyLookup
}

func (s *fmp4Source) Open(readFile func(string) ([]byte, error)) ([]mp4mux.Track, error) {
	keys := s.keys
	if keys == nil {
		keys = func(cenc.KID) ([16]byte, bool) { return [16]byte{}, false }
	}
	ms := make([]mp4mux.FMP4Segment, len(s.segs))
	for i, g := range s.segs {
		path, prot := g.path, g.init.verdict.Protection
		ms[i] = mp4mux.FMP4Segment{
			Stretch: g.stretch,
			Init:    g.init.clear,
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
	return mp4mux.NewFMP4Tracks(s.first.clear, ms, s.roles)
}
