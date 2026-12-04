package dashingest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/queue"
)

// planNow is the fixed instant every TestPlanMPD case plans at.
var planNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// segNos returns the segment numbers of the tasks of repID, in plan order.
func segNos(pl plan, repID string) []uint64 {
	var out []uint64
	for _, t := range pl.tasks {
		if t.RepID == repID {
			out = append(out, t.SegNo)
		}
	}
	return out
}

// heldThrough holds, as enqueued, every segment up to n of every
// representation p plans.
func heldThrough(p *imdp.ParsedMPD, mpdURL string, n uint64) holdings {
	h := holdings{}
	for _, task := range planMPD(planInput{mpd: p, mpdURL: mpdURL, channelID: "ch1", now: planNow}).tasks {
		h[task.RepKey()] = repHolding{enqueued: n}
	}
	return h
}

// sidxOf is the sidx a segmentBaseFile holds, as fetchIndexes returns it.
func sidxOf(file []byte, idxStart, idxEnd uint64) []byte { return file[idxStart : idxEnd+1] }

func TestPlanMPD(t *testing.T) {
	const mpdURL = "https://origin.example.com/live/manifest.mpd"

	manifest, err := os.ReadFile("../../testdata/manifest.mpd")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	staticManifest, err := imdp.Parse(manifest)
	if err != nil {
		t.Fatalf("parse manifest: %v", err)
	}

	// A dynamic MPD with one representation, r0, listing segments 100-105
	// (2 s each, all available at planNow).
	gapMPD := &imdp.ParsedMPD{
		Type:                  imdp.PresentationDynamic,
		AvailabilityStartTime: planNow.Add(-8 * time.Second),
		TimeShiftBufferDepth:  30 * time.Second,
		Periods: []*imdp.ParsedPeriod{{
			ID: "p0",
			AdaptationSets: []*imdp.ParsedAdaptationSet{{
				ID:        "v0",
				MediaType: imdp.MediaVideo,
				Representations: []*imdp.ParsedRepresentation{{
					ID: "r0",
					SegTemplate: &imdp.ParsedSegmentTemplate{
						Timescale: 1, Duration: 2, StartNumber: 100,
						Media: "seg-$Number$.m4s", Init: "init.mp4",
					},
				}},
			}},
		}},
	}
	gapRep := repKey("ch1", "p0", "v0", "r0")

	// A static period long enough for one representation to blow past the
	// per-representation cap.
	hugeMPD := &imdp.ParsedMPD{
		Type: imdp.PresentationStatic,
		Periods: []*imdp.ParsedPeriod{{
			ID:       "p0",
			Duration: 1_000_000 * time.Hour,
			AdaptationSets: []*imdp.ParsedAdaptationSet{{
				ID:        "v0",
				MediaType: imdp.MediaVideo,
				Representations: []*imdp.ParsedRepresentation{{
					ID: "r0",
					SegTemplate: &imdp.ParsedSegmentTemplate{
						Timescale: 90000, Duration: 90000, StartNumber: 1,
						Media: "seg-$Number$.m4s", Init: "init.mp4",
					},
				}},
			}},
		}},
	}

	file, idxStart, idxEnd := segmentBaseFile(t, 1000, 2000, 1500)
	sbMPD := parseMPD(t, segmentBaseMPDFor("https://origin.example.com/video.mp4", idxStart, idxEnd))
	sbRep := repKey("ch1", "p0", "0", "v0")
	dynamicSBMPD := parseMPD(t, strings.Replace(
		segmentBaseMPDFor("https://origin.example.com/video.mp4", idxStart, idxEnd),
		`type="static"`, `type="dynamic" availabilityStartTime="2026-01-01T00:00:00Z"`, 1))
	mixedMPD := parseMPD(t, mixedAddressingMPD("https://origin.example.com/b0.mp4", idxStart, idxEnd))
	mixedB0 := repKey("ch1", "p0", "0", "b0")

	tests := []struct {
		name string
		in   planInput
		// check inspects the plan.
		check func(t *testing.T, pl plan)
	}{
		{
			name: "static template lists every segment and counts them",
			in:   planInput{mpd: staticManifest, mpdURL: "https://origin.example.com/manifest.mpd"},
			check: func(t *testing.T, pl plan) {
				// 5 reps x 15 segments. This pins the output cardinality of
				// testdata/manifest.mpd; do not relax it to make a change pass.
				if len(pl.tasks) != 75 || pl.total != 75 {
					t.Errorf("tasks = %d, total = %d, want 75 and 75", len(pl.tasks), pl.total)
				}
				// The admin UI divides by total, so a real manifest must
				// never be flagged capped.
				if pl.capped {
					t.Error("capped = true for testdata/manifest.mpd, want false")
				}
				// The live edge of each of the 5 reps has priority 0.
				edge := 0
				for _, task := range pl.tasks {
					if task.Priority == 0 {
						edge++
					}
				}
				if edge != 5 {
					t.Errorf("%d tasks with priority 0, want 5", edge)
				}
			},
		},
		{
			name: "static plan lists what is held again",
			in: planInput{mpd: staticManifest, mpdURL: "https://origin.example.com/manifest.mpd",
				held: heldThrough(staticManifest, "https://origin.example.com/manifest.mpd", 15)},
			check: func(t *testing.T, pl plan) {
				if len(pl.tasks) != 75 {
					t.Errorf("tasks = %d, want all 75 again", len(pl.tasks))
				}
			},
		},
		{
			name: "static plan is capped when the enumeration is truncated",
			in:   planInput{mpd: hugeMPD, mpdURL: mpdURL},
			check: func(t *testing.T, pl plan) {
				if !pl.capped || pl.total != 100_000 {
					t.Errorf("capped = %v, total = %d, want true and 100000", pl.capped, pl.total)
				}
			},
		},
		{
			name: "dynamic plan has no total",
			in:   planInput{mpd: gapMPD, mpdURL: mpdURL, channelID: "ch1", now: planNow, held: holdings{}},
			check: func(t *testing.T, pl plan) {
				if pl.total != 0 || pl.capped {
					t.Errorf("total = %d, capped = %v, want a dynamic plan to have neither", pl.total, pl.capped)
				}
				if len(pl.tasks) == 0 {
					t.Error("no tasks for a dynamic MPD with nothing held")
				}
			},
		},
		{
			name: "dynamic plan lists only what is newer than enqueued",
			in: planInput{mpd: gapMPD, mpdURL: mpdURL, channelID: "ch1", now: planNow,
				held: holdings{gapRep: {enqueued: 102}}},
			check: func(t *testing.T, pl plan) {
				if got := segNos(pl, "r0"); len(got) == 0 || got[0] != 103 {
					t.Errorf("segments = %v, want to start at 103", got)
				}
			},
		},
		{
			name: "dynamic plan includes gaps below the stored high-water mark",
			in: planInput{mpd: gapMPD, mpdURL: "https://origin.example.com/live/manifest.mpd", channelID: "ch1", now: planNow,
				held: holdings{gapRep: {
					enqueued:  105,
					storedMax: 104,
					stored:    map[uint64]struct{}{100: {}, 101: {}, 103: {}, 104: {}},
				}}},
			check: func(t *testing.T, pl plan) {
				if len(pl.tasks) != 1 || pl.tasks[0].SegNo != 102 {
					t.Fatalf("tasks = %v, want exactly the gap 102", segNos(pl, "r0"))
				}
				if got := pl.tasks[0].URL; got != "https://origin.example.com/live/seg-102.m4s" {
					t.Errorf("URL = %s", got)
				}
			},
		},
		{
			name: "SegmentBase tasks address the subsegments of the sidx",
			in: planInput{mpd: sbMPD, mpdURL: "https://origin.example.com/manifest.mpd", channelID: "ch1",
				indexes: map[string]sidxResult{sbRep: {
					init: imdp.ByteRange{Start: 0, End: sbInitSize - 1},
					sidx: sidxOf(file, idxStart, idxEnd),
				}}},
			check: func(t *testing.T, pl plan) {
				if len(pl.tasks) != 3 || pl.total != 3 {
					t.Fatalf("tasks = %d, total = %d, want 3 and 3", len(pl.tasks), pl.total)
				}
				mediaStart := idxEnd + 1
				wantStart := []uint64{mediaStart, mediaStart + 1000, mediaStart + 3000}
				for i, task := range pl.tasks {
					if task.SegNo != uint64(i+1) || task.RangeStart != wantStart[i] {
						t.Errorf("task %d = seg %d from byte %d, want seg %d from byte %d",
							i, task.SegNo, task.RangeStart, i+1, wantStart[i])
					}
					if task.InitRangeStart != 0 || task.InitRangeEnd != sbInitSize-1 {
						t.Errorf("task %d init range = %d-%d, want 0-%d",
							i, task.InitRangeStart, task.InitRangeEnd, sbInitSize-1)
					}
				}
			},
		},
		{
			name: "dynamic SegmentBase plan lists only what is newer than enqueued",
			in: planInput{mpd: dynamicSBMPD, mpdURL: "https://origin.example.com/manifest.mpd", channelID: "ch1",
				held: holdings{sbRep: {enqueued: 2}},
				indexes: map[string]sidxResult{sbRep: {
					init: imdp.ByteRange{Start: 0, End: sbInitSize - 1},
					sidx: sidxOf(file, idxStart, idxEnd),
				}}},
			check: func(t *testing.T, pl plan) {
				if len(pl.tasks) != 1 || pl.tasks[0].SegNo != 3 || pl.total != 0 {
					t.Errorf("tasks = %v, total = %d, want only segment 3 and no total", segNos(pl, "v0"), pl.total)
				}
			},
		},
		{
			name: "a SegmentBase representation whose sidx failed has no tasks",
			in: planInput{mpd: sbMPD, mpdURL: "https://origin.example.com/manifest.mpd", channelID: "ch1",
				indexes: map[string]sidxResult{sbRep: {
					init: imdp.ByteRange{Start: 0, End: sbInitSize - 1},
					err:  errors.New("HTTP 500"),
				}}},
			check: func(t *testing.T, pl plan) {
				if len(pl.tasks) != 0 {
					t.Errorf("tasks = %d, want none", len(pl.tasks))
				}
			},
		},
		{
			name: "a SegmentBase representation whose sidx is not a sidx has no tasks",
			in: planInput{mpd: sbMPD, mpdURL: "https://origin.example.com/manifest.mpd", channelID: "ch1",
				indexes: map[string]sidxResult{sbRep: {sidx: file[:sbInitSize]}}},
			check: func(t *testing.T, pl plan) {
				if len(pl.tasks) != 0 {
					t.Errorf("tasks = %d, want none", len(pl.tasks))
				}
			},
		},
		{
			name: "mixed AdaptationSet lists every init on every task",
			in: planInput{mpd: mixedMPD, mpdURL: "https://origin.example.com/manifest.mpd", channelID: "ch1",
				indexes: map[string]sidxResult{mixedB0: {
					init: imdp.ByteRange{Start: 0, End: sbInitSize - 1},
					sidx: sidxOf(file, idxStart, idxEnd),
				}}},
			check: func(t *testing.T, pl plan) {
				byRep := map[string]int{}
				for _, task := range pl.tasks {
					byRep[task.RepID]++
					want := []string{"t0", "b0"}
					if task.RepID == "a0" {
						want = []string{"a0"}
					}
					var got []string
					for _, ref := range task.ASInits {
						got = append(got, ref.RepID)
					}
					if !slices.Equal(got, want) {
						t.Errorf("task %s/%d lists the inits of %v, want %v", task.RepID, task.SegNo, got, want)
					}
					for _, ref := range task.ASInits {
						if ref.RepID == "b0" && (ref.InitURL != "https://origin.example.com/b0.mp4" || ref.InitRangeStart != 0 || ref.InitRangeEnd != sbInitSize-1) {
							t.Errorf("b0's init ref = %+v, want b0.mp4 bytes 0-%d", ref, sbInitSize-1)
						}
					}
				}
				if byRep["t0"] != 2 || byRep["b0"] != 3 || byRep["a0"] != 2 {
					t.Errorf("tasks per representation = %v, want t0:2 b0:3 a0:2", byRep)
				}
			},
		},
		{
			name: "mixed AdaptationSet still lists the SegmentBase init when its sidx failed",
			in: planInput{mpd: mixedMPD, mpdURL: "https://origin.example.com/manifest.mpd", channelID: "ch1",
				indexes: map[string]sidxResult{mixedB0: {
					init: imdp.ByteRange{Start: 0, End: sbInitSize - 1},
					err:  errors.New("HTTP 500"),
				}}},
			check: func(t *testing.T, pl plan) {
				for _, task := range pl.tasks {
					var got []string
					var b0 queue.InitRef
					for _, ref := range task.ASInits {
						got = append(got, ref.RepID)
						if ref.RepID == "b0" {
							b0 = ref
						}
					}
					want := []string{"t0", "b0"}
					if task.RepID == "a0" {
						want = []string{"a0"}
					}
					if !slices.Equal(got, want) {
						t.Errorf("task %s/%d lists the inits of %v, want %v", task.RepID, task.SegNo, got, want)
					}
					if task.RepID != "a0" && b0.InitRangeEnd != sbInitSize-1 {
						t.Errorf("b0's init range ends at %d, want %d", b0.InitRangeEnd, sbInitSize-1)
					}
				}
				if got := segNos(pl, "b0"); len(got) != 0 {
					t.Errorf("b0 has tasks %v, want none", got)
				}
			},
		},
		{
			name: "tasks come in presentation order across representations",
			in:   planInput{mpd: mixedMPD, mpdURL: "https://origin.example.com/manifest.mpd", channelID: "ch1"},
			check: func(t *testing.T, pl plan) {
				for i := 1; i < len(pl.tasks); i++ {
					if pl.tasks[i].Priority < pl.tasks[i-1].Priority {
						t.Fatalf("task %d has priority %d after %d", i, pl.tasks[i].Priority, pl.tasks[i-1].Priority)
					}
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if in.now.IsZero() {
				in.now = planNow
			}
			if in.channelID == "" {
				in.channelID = "ch1"
			}
			tc.check(t, planMPD(in))
		})
	}
}

// What the gateway holds decides what a dynamic MPD is asked for.
func TestHoldings(t *testing.T) {
	h := holdings{
		"r": {enqueued: 10, storedMax: 8, stored: map[uint64]struct{}{6: {}, 8: {}}},
	}
	if got := h.top("r"); got != 10 {
		t.Errorf("top = %d, want the enqueued 10", got)
	}
	if got := h.top("other"); got != 0 {
		t.Errorf("top of an unknown rep = %d, want 0", got)
	}
	for _, tc := range []struct {
		seg  uint64
		want bool
	}{
		{11, true},  // newer than enqueued
		{10, false}, // enqueued, above the stored high-water mark
		{9, false},
		{7, true},  // a gap below the stored high-water mark
		{6, false}, // stored
	} {
		if got := h.wants("r", tc.seg); got != tc.want {
			t.Errorf("wants(%d) = %v, want %v", tc.seg, got, tc.want)
		}
	}

	// The index let 1..4 go; 6 is a gap it never held.
	bounded := holdings{
		"r": {enqueued: 10, storedMax: 10, stored: map[uint64]struct{}{5: {}, 7: {}, 8: {}, 9: {}, 10: {}}, letGo: 4},
	}
	for _, tc := range []struct {
		seg  uint64
		want bool
	}{
		{3, false}, // let go
		{4, false},
		{6, true}, // a gap above what was let go
	} {
		if got := bounded.wants("r", tc.seg); got != tc.want {
			t.Errorf("bounded wants(%d) = %v, want %v", tc.seg, got, tc.want)
		}
	}
}

// A bounded index lets go what its full ring pushes out. An origin that
// lists more than the ring holds must not have those segments fetched back
// on every poll, each refetch pushing out another; a gap above them that the
// index never held is still fetched.
func TestPollSkipsWhatABoundedIndexLetGo(t *testing.T) {
	ci := index.NewChannelIndex(index.PublishImmediately, index.Retention{Bounded: true})
	w, broker := newRestartWatcher(ci)
	ref := index.RepRef{PeriodID: "p0", ASID: "0", RepID: "v0", MediaType: "video"}
	commit := func(n uint64) {
		ci.Commit(ref, index.SegmentState{SegNo: n, StartPTS: int64(n) * 2, EndPTS: int64(n)*2 + 2, Timescale: 1})
	}
	mpd := func() *imdp.ParsedMPD { return liveMPD(t, ast0, 1, 151) }

	w.processMPD(context.Background(), mpd(), nil)
	if got := drain(broker)["p0"]; !slices.Equal(got, seq(1, 151)) {
		t.Fatalf("first poll queued %v, want 1..151", got)
	}
	// 150 commits into a ring of 120 push out 1..30; 140 is never stored.
	for n := uint64(1); n <= 151; n++ {
		if n != 140 {
			commit(n)
		}
	}
	if got := ci.FindRep("p0", "0", "v0").LetGo(); got != 30 {
		t.Errorf("LetGo = %d, want the ring to have let 1..30 go", got)
	}

	w.processMPD(context.Background(), mpd(), nil)
	if got := drain(broker)["p0"]; !slices.Equal(got, []uint64{140}) {
		t.Errorf("next poll queued %v, want only the never-held 140", got)
	}
	// Storing 140 pushes out 31, which is not fetched back either.
	commit(140)
	w.processMPD(context.Background(), mpd(), nil)
	if got := drain(broker)["p0"]; len(got) != 0 {
		t.Errorf("poll after the gap was filled queued %v, want nothing", got)
	}
}

// fetchIndexes asks the origin for exactly the byte ranges the MPD names, and
// probes the head of the file for the init only when the MPD gives no range.
func TestFetchIndexesAsksForTheRangesTheMPDNames(t *testing.T) {
	file, idxStart, idxEnd := segmentBaseFile(t, 1000, 2000)

	t.Run("an MPD that names the init range", func(t *testing.T) {
		rec := &rangeOrigin{}
		origin := startRangeOrigin(t, file, rec)
		p := parseMPD(t, segmentBaseMPDFor(origin.URL+"/video.mp4", idxStart, idxEnd))
		fs := segmentBaseFetches(p, origin.URL+"/manifest.mpd", "ch")
		got := segmentBaseWatcher(t).fetchIndexes(context.Background(), fs)

		rec.mu.Lock()
		defer rec.mu.Unlock()
		if want := []string{fmt.Sprintf("bytes=%d-%d", idxStart, idxEnd)}; !slices.Equal(rec.ranges, want) {
			t.Errorf("requests = %v, want only the index %v", rec.ranges, want)
		}
		res := got[repKey("ch", "p0", "0", "v0")]
		if res.err != nil || len(res.sidx) == 0 {
			t.Errorf("result = %+v, want the sidx bytes", res)
		}
		if res.init != (imdp.ByteRange{Start: 0, End: sbInitSize - 1}) {
			t.Errorf("init = %+v, want the MPD's 0-%d", res.init, sbInitSize-1)
		}
	})

	t.Run("an MPD with no init range", func(t *testing.T) {
		rec := &rangeOrigin{}
		origin := startRangeOrigin(t, file, rec)
		raw := segmentBaseMPDFor(origin.URL+"/video.mp4", idxStart, idxEnd)
		raw = strings.Replace(raw, fmt.Sprintf(`<Initialization range="0-%d"/>`, sbInitSize-1), `<Initialization/>`, 1)
		p := parseMPD(t, raw)
		fs := segmentBaseFetches(p, origin.URL+"/manifest.mpd", "ch")
		if len(fs) != 1 || !fs[0].probeInit {
			t.Fatalf("fetches = %+v, want one that probes the init", fs)
		}
		got := segmentBaseWatcher(t).fetchIndexes(context.Background(), fs)

		rec.mu.Lock()
		defer rec.mu.Unlock()
		want := []string{"bytes=0-65535", fmt.Sprintf("bytes=%d-%d", idxStart, idxEnd)}
		if !slices.Equal(rec.ranges, want) {
			t.Errorf("requests = %v, want %v", rec.ranges, want)
		}
		res := got[fs[0].repKey]
		if res.err != nil {
			t.Fatalf("err = %v", res.err)
		}
		// The test file's init bytes hold no moov box, so the probe finds
		// none and the range stays empty: the fetcher then downloads the
		// whole file.
		if res.init != (imdp.ByteRange{}) {
			t.Errorf("init = %+v, want no range when the probe finds no moov", res.init)
		}
	})
}
