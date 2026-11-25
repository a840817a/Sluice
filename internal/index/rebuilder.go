package index

import (
	"log/slog"

	"github.com/a840817a/sluice/internal/store"
)

// RebuildFromDisk scans the data directory and populates ci with COMMITTED
// SegmentState entries for every segment stored there, then runs the A/V
// barrier so that only properly time-aligned segments are published. Each
// representation's ring has ci's capacity: an index that keeps everything
// (the VOD index, or a channel keeping all segments) loads the whole recorded
// history, regardless of the stream length. The rebuild expires nothing and
// deletes nothing.
//
// The directories come from store.ScanChannel, which reads back the layout
// store.RepLocation writes, IDs and all (ADR-0006). Each representation's
// segments, with their timing, come from store.RepLocation.Segments.
//
// Segments are committed in segment order, so a bounded ring keeps the
// newest, and then published under the index's policy per period:
// time-aligned segments under the A/V barrier, all of them under
// PublishImmediately.
func RebuildFromDisk(ci *ChannelIndex, dataDir, channelID string) error {
	periods, err := store.ScanChannel(dataDir, channelID)
	if err != nil {
		return err
	}

	for _, pd := range periods {
		ps := ci.Period(pd.ID)
		for _, ad := range pd.AdaptationSets {
			for _, loc := range ad.Reps {
				segs, err := loc.Segments()
				if err != nil {
					slog.Warn("skipping representation: segments unreadable", "rep", loc.RepID, "err", err)
					continue
				}
				// A representation with nothing to serve, such as one whose
				// init is not ready, must not leave an empty AdaptationSet
				// blocking the other tracks' A/V barrier.
				if len(segs) == 0 {
					continue
				}
				as := ps.AS(ad.ID)
				as.SetMediaType(ad.MediaType)
				rep := as.rep(loc.RepID)
				for _, s := range segs {
					rep.commit(stateOf(s))
				}
			}
		}

		// After all AdaptationSets for this period are committed, publish
		// under the index's policy — the channel's, so the rebuilt index
		// shows what the live one did.
		ci.publishCommitted(ps)
	}
	return nil
}
