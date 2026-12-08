package presentation

import (
	"fmt"
	"strings"
	"time"

	"github.com/a840817a/sluice/internal/hlsout"
	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/manifest"
)

// VODCuts says, for each output of a VOD channel, where playback ends short
// of what is stored: a hole in the segment numbers of timed audio or video
// ends the DASH manifest and a rendition's HLS playlist at the hole, and what
// is stored after it is not served. It is empty for a VOD with no hole, for
// a channel that is not VOD, and for holes in text or in Representations
// that say nothing of time.
//
// It asks the generators of the outputs themselves (manifest.ServedVODCut,
// hlsout.ServedVODCut) over the configuration and the periods Generator.DASH
// and Generator.Media use, so what it says is what is served. Each line names
// one output; HLS renditions that end at the same place share one.
func (g *Generator) VODCuts(ch Channel, snap index.Snapshot) []string {
	if !ch.VOD {
		return nil
	}
	var lines []string

	if p, cfg, err := g.dashInput(ch, snap); err == nil && p != nil {
		if cut, ok := manifest.ServedVODCut(p, snap, cfg); ok {
			lines = append(lines, cutLine("DASH manifest", "ends", cut.PeriodID, cut.End))
		}
	}

	if ch.Tracks.ServesHLS && ch.Tracks.Ready {
		var repIDs []string
		for _, v := range ch.Tracks.Variants {
			repIDs = append(repIDs, v.RepID)
		}
		for _, r := range ch.Tracks.Renditions {
			repIDs = append(repIDs, r.RepID)
		}
		// Renditions that end at one place are named together, in the order
		// the first of them is listed.
		type end struct {
			period string
			at     time.Duration
		}
		var order []end
		reps := make(map[end][]string)
		for _, id := range repIDs {
			cut, ok := hlsout.ServedVODCut(ch.Index.Timeline(id, ch.PeriodDocOrder()))
			if !ok {
				continue
			}
			e := end{cut.PeriodID, cut.End}
			if reps[e] == nil {
				order = append(order, e)
			}
			reps[e] = append(reps[e], id)
		}
		for _, e := range order {
			what, verb := "HLS playlist of "+strings.Join(reps[e], ", "), "ends"
			if len(reps[e]) > 1 {
				what, verb = "HLS playlists of "+strings.Join(reps[e], ", "), "end"
			}
			lines = append(lines, cutLine(what, verb, e.period, e.at))
		}
	}
	return lines
}

// cutLine is what an operator is told of one output that ends short.
func cutLine(output, verb, periodID string, end time.Duration) string {
	return fmt.Sprintf("%s %s %s into the VOD, in period %q: segments stored after a hole in the segment numbers are not served",
		output, verb, end.Round(time.Millisecond), periodID)
}
