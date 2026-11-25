package index

import "github.com/a840817a/sluice/internal/store"

// RecordOf is the sidecar record of seg: what a restart cannot read back
// from the segment file itself.
func RecordOf(seg SegmentState) store.SegmentMeta {
	return store.SegmentMeta{
		SegNo:         seg.SegNo,
		StartPTS:      seg.StartPTS,
		EndPTS:        seg.EndPTS,
		Timescale:     seg.Timescale,
		Discontinuity: seg.Discontinuity,
		KeyURI:        seg.KeyURI,
		IV:            seg.IV,
	}
}

// stateOf is the committed state a rebuild gives a segment read back from
// disk.
func stateOf(s store.StoredSegment) SegmentState {
	return SegmentState{
		SegNo:         s.SegNo,
		StartPTS:      s.StartPTS,
		EndPTS:        s.EndPTS,
		Timescale:     s.Timescale,
		Path:          s.Path,
		InitPath:      s.InitPath,
		Discontinuity: s.Discontinuity,
		KeyURI:        s.KeyURI,
		IV:            s.IV,
	}
}
