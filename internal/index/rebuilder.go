package index

import (
	"log/slog"
	"slices"

	"github.com/a840817a/sluice/internal/store"
)

// RebuildFromDisk scans the data directory and populates ci with COMMITTED
// SegmentState entries for every segment stored there, then runs the A/V
// barrier so that only properly time-aligned segments are published. Each
// representation's ring has ci's capacity: an index that keeps everything
// (the VOD index, or a channel keeping all segments) loads the whole recorded
// history, regardless of the stream length. The rebuild expires nothing and
// deletes no segment file.
//
// An index that is bounded and deletes what expires (a window channel under
// cleanup on_expire) also collects what it lets go of while it rebuilds, for
// the next Commit to report in its Removed list: what a full ring evicts, and
// the files of a representation whose ring ended full that Segments did not
// return and that are numbered below the ring's lowest, such as ones that
// stayed after an earlier run kept everything. A ring that is not full, and
// a representation the rebuild could not read, collect nothing beyond what
// the ring evicts: a file it could not place is not shown to be surplus.
// Every other index collects nothing. An index that Trims also sets each
// representation's letGo to one below its lowest segment held, so that a
// DASH watcher does not fetch back what an earlier run trimmed.
//
// It also removes the .tmp- files a killed write left in the
// representation directories it reads. That is safe only while no writer is
// active in them, which every caller guarantees: it runs at start, or in
// the VOD transition's rebuild under the media gate.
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
	collect := ci.retention.Bounded && ci.retention.DeleteExpired
	var surplus []surplusFile

	for _, pd := range periods {
		ps := ci.Period(pd.ID)
		for _, ad := range pd.AdaptationSets {
			for _, loc := range ad.Reps {
				if err := store.RemoveTempFiles(loc.Dir()); err != nil {
					slog.Warn("removing leftover temp files failed", "rep", loc.RepID, "err", err)
				}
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
				var leftGo []string
				for _, s := range segs {
					if _, evicted := rep.commit(stateOf(s)); evicted != nil && collect && evicted.Path != "" {
						leftGo = append(leftGo, evicted.Path)
					}
				}
				if ci.retention.Trims {
					// What a trim removed before this restart is not held, and
					// must not look like a gap to a DASH watcher, which would
					// fetch it again: let go everything below the lowest
					// segment held.
					if low := lowestSegNo(segs); low > 0 {
						rep.letGoThrough(low - 1)
					}
				}
				if collect {
					leftGo = append(leftGo, belowRing(rep, loc, segs)...)
					for _, path := range leftGo {
						surplus = append(surplus, surplusFile{rep: rep, path: path})
					}
				}
			}
		}

		// After all AdaptationSets for this period are committed, publish
		// under the index's policy — the channel's, so the rebuilt index
		// shows what the live one did.
		ci.publishCommitted(ps)
	}
	if len(surplus) > 0 {
		ci.retainMu.Lock()
		ci.surplus = append(ci.surplus, surplus...)
		ci.retainMu.Unlock()
	}
	return nil
}

// belowRing returns the paths of rep's files that segs, what loc.Segments
// returned, does not cover and that are numbered below the lowest segment a
// full ring holds, and raises rep's letGo over them. It returns nothing for
// a ring that is not full.
func belowRing(rep *RepresentationState, loc store.RepLocation, segs []store.StoredSegment) []string {
	lowest, full := rep.ringLowest()
	if !full {
		return nil
	}
	files, err := store.RepFiles(loc.Dir())
	if err != nil {
		slog.Warn("listing representation files failed", "rep", loc.RepID, "err", err)
		return nil
	}
	read := make(map[uint64]struct{}, len(segs))
	for _, s := range segs {
		read[s.SegNo] = struct{}{}
	}
	var paths []string
	for n, f := range files {
		if _, ok := read[n]; ok || n >= lowest {
			continue
		}
		paths = append(paths, f.Path)
		rep.letGoThrough(n)
	}
	slices.Sort(paths)
	return paths
}

// lowestSegNo returns the lowest segment number in segs, which is not empty.
func lowestSegNo(segs []store.StoredSegment) uint64 {
	low := segs[0].SegNo
	for _, s := range segs {
		low = min(low, s.SegNo)
	}
	return low
}
