// Package dashingest polls a channel's DASH origin: it watches the MPD and
// turns what it advertises into segment download tasks.
//
// It is the DASH counterpart of internal/hlsingest. Everything downstream of
// the queue — fetching, validating, storing, indexing, publishing — is shared
// with HLS and lives in internal/pipeline, so this package holds only what is
// specific to reading a DASH manifest.
package dashingest

import (
	"time"

	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// ASRef names an AdaptationSet of a parsed MPD.
type ASRef struct{ PeriodID, ASID string }

// InitLists maps an AdaptationSet to the inits of those of its
// representations one discovery path locates, in the MPD's order.
type InitLists map[ASRef][]queue.InitRef

// shareASInits gives every task the init of each representation of its
// AdaptationSet that any of lists locates, in p's representation order.
// SegmentTemplate/SegmentList and SegmentBase representations are discovered
// separately, and one AdaptationSet may mix them: deciding it from either
// half alone could decrypt it while the other half has no key.
func shareASInits(p *imdp.ParsedMPD, tasks []*queue.SegmentTask, lists ...InitLists) {
	merged := make(map[ASRef][]queue.InitRef)
	for _, period := range p.Periods {
		for _, as := range period.AdaptationSets {
			ref := ASRef{PeriodID: period.ID, ASID: as.ID}
			var all []queue.InitRef
			for _, rep := range as.Representations {
			find:
				for _, l := range lists {
					for _, init := range l[ref] {
						if init.RepID == rep.ID {
							all = append(all, init)
							break find
						}
					}
				}
			}
			merged[ref] = all
		}
	}
	for _, t := range tasks {
		t.ASInits = merged[ASRef{PeriodID: t.PeriodID, ASID: t.ASID}]
	}
}

// liveDeadline returns the absolute deadline after which segments listed at
// now are stale. For static MPDs it returns zero (no deadline).
func liveDeadline(p *imdp.ParsedMPD, now time.Time) time.Time {
	if p.Type != imdp.PresentationDynamic {
		return time.Time{}
	}
	if p.TimeShiftBufferDepth > 0 {
		return now.Add(p.TimeShiftBufferDepth)
	}
	// Fallback: 30 seconds
	return now.Add(30 * time.Second)
}

// repKey delegates to queue.RepKey so this package's lastKnown/presentMax maps
// and the processor's per-representation maps cannot drift apart on formatting.
func repKey(channelID, periodID, asID, repID string) string {
	return queue.RepKey(channelID, periodID, asID, repID)
}
