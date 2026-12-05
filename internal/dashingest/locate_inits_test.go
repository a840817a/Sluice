package dashingest

import (
	"fmt"
	"slices"
	"testing"
	"time"

	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// A SegmentBase AdaptationSet whose MPD names no init range has its inits
// probed at ingest. Locate must name the same init for every representation
// of the AdaptationSet as planning did, the siblings' included: a sibling
// left at {0,0} reads as "the whole file" to the fetcher.
func TestLocateAgreesWithPlanOnSegmentBaseInits(t *testing.T) {
	file, idxStart, idxEnd := segmentBaseFile(t, 1000, 2000)
	rep := func(id string) string {
		return fmt.Sprintf(`<Representation id="%s" bandwidth="800000"><BaseURL>https://o.test/%s.mp4</BaseURL>
<SegmentBase timescale="90000" indexRange="%d-%d"/></Representation>`, id, id, idxStart, idxEnd)
	}
	raw := `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT2S">
<Period id="p0"><AdaptationSet id="1" mimeType="video/mp4" contentType="video">` + rep("v0") + rep("v1") + `</AdaptationSet></Period></MPD>`

	d := NewDescription(t.TempDir(), "ch", nil)
	p := d.Accept(nil, parseMPD(t, raw), nil, time.Now())
	const mpdURL = "https://o.test/m.mpd"

	// Each representation's probe found a different init size.
	probed := map[string]imdp.ByteRange{"v0": {Start: 0, End: 149}, "v1": {Start: 0, End: 199}}
	indexes := map[string]sidxResult{}
	for id, r := range probed {
		indexes[repKey("ch", p.Periods[0].ID, p.Periods[0].AdaptationSets[0].ID, id)] = sidxResult{init: r, sidx: sidxOf(file, idxStart, idxEnd)}
	}
	pl := planMPD(planInput{mpd: p, mpdURL: mpdURL, channelID: "ch", indexes: indexes})

	var planned, recorded []*queue.SegmentTask
	seen := map[string]bool{}
	for _, task := range pl.tasks {
		if seen[task.RepID] {
			continue
		}
		seen[task.RepID] = true
		planned = append(planned, task)
		// What the withheld record keeps.
		recorded = append(recorded, &queue.SegmentTask{
			ChannelID: task.ChannelID, PeriodID: task.PeriodID, ASID: task.ASID, RepID: task.RepID,
			SegNo: task.SegNo, Duration: task.Duration, Timescale: task.Timescale,
			RangeStart: task.RangeStart, RangeEnd: task.RangeEnd,
			InitRangeStart: task.InitRangeStart, InitRangeEnd: task.InitRangeEnd,
			DASHFields: queue.DASHFields{Time: task.Time},
		})
	}
	if len(planned) != 2 {
		t.Fatalf("planned tasks of %d representations, want 2", len(planned))
	}
	for _, task := range planned {
		for _, ref := range task.ASInits {
			if want := probed[ref.RepID]; ref.InitRangeStart != want.Start || ref.InitRangeEnd != want.End {
				t.Errorf("planned %s lists init %s as %d-%d, want the probed %d-%d",
					task.RepID, ref.RepID, ref.InitRangeStart, ref.InitRangeEnd, want.Start, want.End)
			}
		}
	}

	located, unlocated := d.Locate(mpdURL, recorded)
	if len(located) != 2 || len(unlocated) != 0 {
		t.Fatalf("located %d, unlocated %d, want 2 and 0", len(located), len(unlocated))
	}
	for i, got := range located {
		want := planned[i]
		if got.URL != want.URL || got.RangeStart != want.RangeStart || got.RangeEnd != want.RangeEnd ||
			got.InitURL != want.InitURL || got.InitRangeStart != want.InitRangeStart || got.InitRangeEnd != want.InitRangeEnd {
			t.Errorf("%s: located %s %d-%d init %s %d-%d, planned %s %d-%d init %s %d-%d", want.RepID,
				got.URL, got.RangeStart, got.RangeEnd, got.InitURL, got.InitRangeStart, got.InitRangeEnd,
				want.URL, want.RangeStart, want.RangeEnd, want.InitURL, want.InitRangeStart, want.InitRangeEnd)
		}
		if !slices.Equal(got.ASInits, want.ASInits) {
			t.Errorf("%s: located ASInits %+v, planned %+v", want.RepID, got.ASInits, want.ASInits)
		}
	}
}
