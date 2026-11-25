// Package indextest builds index fixtures for other packages' tests by
// committing segments the way ingest does, so a fixture is shaped by the same
// barrier and publish policy as the real index.
package indextest

import (
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/index"
)

// Seg is one segment to commit into one representation.
type Seg struct {
	Ref   index.RepRef
	State index.SegmentState
}

// Segs pairs each state with ref.
func Segs(ref index.RepRef, states ...index.SegmentState) []Seg {
	out := make([]Seg, len(states))
	for i, s := range states {
		out[i] = Seg{Ref: ref, State: s}
	}
	return out
}

// Publish commits segs in order and fails the test if any of them is still
// held back afterwards, for example by the A/V barrier waiting on a track that
// has no segment yet. A fixture whose segments never reach players would pass
// against output no player can play.
func Publish(t testing.TB, ci *index.ChannelIndex, segs ...Seg) {
	t.Helper()
	for _, s := range segs {
		ci.Commit(s.Ref, 0, s.State)
	}
	snap := ci.Snapshot()
	missing := make(map[index.RepRef][]uint64)
	for _, s := range segs {
		published := snap.Published(s.Ref.PeriodID, s.Ref.ASID, s.Ref.RepID)
		if !slices.ContainsFunc(published, func(p index.SegmentState) bool { return p.SegNo == s.State.SegNo }) {
			missing[s.Ref] = append(missing[s.Ref], s.State.SegNo)
		}
	}
	for ref, nos := range missing {
		t.Fatalf("segments %v of %s/%s/%s were committed but not published", nos, ref.PeriodID, ref.ASID, ref.RepID)
	}
}
