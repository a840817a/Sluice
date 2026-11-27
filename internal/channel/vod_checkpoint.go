package channel

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// checkpointMedia runs only after ingest has stopped. HLS metadata appends
// are best-effort during live serving, so repair them from the in-memory index
// where possible, then make the segment directory entries durable.
//
// Every failure is returned as a warning rather than an error: the rebuild
// that follows reads whatever is on disk, and it already skips an MPEG-TS or
// WebVTT segment with no sidecar record (index/rebuilder.go), so a missing
// record costs that one segment, not the whole VOD. fMP4 segments carry their
// own timing and need no record.
//
// It does not observe cancellation. It is local disk work inside publication,
// and publication, once started, completes: Stop joins it rather than leaving
// a half-committed VOD behind.
func (v vodAsset) checkpointMedia(rt *channelRuntime) []string {
	if _, err := os.Stat(store.PeriodsDir(v.dataDir, rt.ID)); err != nil {
		if os.IsNotExist(err) {
			return nil // no media was ever stored for this channel
		}
		return []string{fmt.Sprintf("checkpoint media: %v", err)}
	}
	var warnings []string
	if rt.Source != nil && rt.Source.PersistsSegmentMeta() {
		// Group in-memory segments by their representation directory once;
		// scanning every retained segment for every directory makes a
		// many-representation HLS asset quadratic at precisely the point it
		// is trying to finish.
		knownByDir := make(map[string][]store.SegmentMeta)
		rt.liveIndex.ForEachRep(func(_ index.RepRef, rep *index.RepresentationState) {
			for _, seg := range rep.Held() {
				dir := filepath.Dir(seg.Path)
				knownByDir[dir] = append(knownByDir[dir], index.RecordOf(seg))
			}
		})
		periods, err := store.ScanChannel(v.dataDir, rt.ID)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("checkpoint media: %v", err))
		}
		for _, p := range periods {
			for _, as := range p.AdaptationSets {
				for _, loc := range as.Reps {
					unplaced, err := loc.RepairRecords(knownByDir[loc.Dir()])
					if err != nil {
						warnings = append(warnings, fmt.Sprintf("repair sidecar %s: %v", loc.SidecarPath(), err))
					}
					// One warning per directory, however many segments: a
					// status poll carries every warning, and a large stray
					// history would otherwise flood it.
					if len(unplaced) > 0 {
						warnings = append(warnings, fmt.Sprintf("%d segment(s) in %s have no restart metadata and are left out of the VOD (first: segment %d)", len(unplaced), loc.Dir(), unplaced[0]))
					}
				}
			}
		}
	}
	// Segment writers already sync file contents; persist their directory
	// entries bottom-up before making the channel's completed state durable.
	for _, err := range store.SyncChannel(v.dataDir, rt.ID) {
		warnings = append(warnings, fmt.Sprintf("sync %v", err))
	}
	for _, dir := range []string{v.dir(rt.ID), v.dataDir} {
		if err := store.SyncDir(dir); err != nil {
			warnings = append(warnings, fmt.Sprintf("sync %s: %v", dir, err))
		}
	}
	return warnings
}
