package dashingest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/index/indextest"
	imdp "github.com/a840817a/sluice/internal/mpd"
	"github.com/a840817a/sluice/internal/store"
)

// periodsMPD is a static MPD with one period per id, each listing one
// representation per repID, or "v-{id}" when there is none.
func periodsMPD(t *testing.T, ids []string, repIDs ...string) (*imdp.ParsedMPD, []byte) {
	t.Helper()
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static" mediaPresentationDuration="PT10S">`)
	for _, id := range ids {
		fmt.Fprintf(&b, `<Period id="%s"><AdaptationSet mimeType="video/mp4"><SegmentTemplate timescale="1" duration="2" media="$Number$.m4s"/>`, id)
		reps := repIDs
		if len(reps) == 0 {
			reps = []string{"v-" + id}
		}
		for _, rep := range reps {
			fmt.Fprintf(&b, `<Representation id="%s" bandwidth="1"/>`, rep)
		}
		b.WriteString(`</AdaptationSet></Period>`)
	}
	b.WriteString(`</MPD>`)
	raw := []byte(b.String())
	p, err := imdp.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p, raw
}

// storedPeriods is an index that holds a segment in each of periods.
func storedPeriods(t *testing.T, periods ...string) *index.ChannelIndex {
	t.Helper()
	ci := index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})
	for _, id := range periods {
		indextest.Publish(t, ci, indextest.Segs(index.RepRef{PeriodID: id, ASID: "0", RepID: "v", MediaType: index.MediaVideo}, index.SegmentState{SegNo: 1, StartPTS: 0, EndPTS: 2, Timescale: 1})...)
	}
	return ci
}

// An origin period restarts into a new gateway period when the live edge
// moves back below what the gateway holds, or when the presentation's
// availabilityStartTime changes; a static MPD, or no record of what is held,
// never starts one (ADR-0007).
func TestAcceptStartsARestartPeriod(t *testing.T) {
	static := liveMPD(t, ast0.Add(time.Minute), 1, 3)
	static.Type = imdp.PresentationStatic
	holds14 := func(k string) uint64 {
		if k == repKey("ch", "p0", "0", "v0") {
			return 14
		}
		return 0
	}
	for _, tc := range []struct {
		name  string
		after *imdp.ParsedMPD
		held  func(string) uint64
		want  string
	}{
		{"live edge moved back", liveMPD(t, ast0, 1, 6), holds14, "p0.r1"},
		{"new availabilityStartTime", liveMPD(t, ast0.Add(time.Minute), 10, 5), holds14, "p0.r1"},
		{"live edge moved forward", liveMPD(t, ast0, 12, 6), holds14, "p0"},
		{"nothing held", liveMPD(t, ast0, 1, 6), func(string) uint64 { return 0 }, "p0"},
		{"no held", liveMPD(t, ast0.Add(time.Minute), 1, 6), nil, "p0"},
		{"static", static, holds14, "p0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDescription("", "ch", index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}))
			d.Accept(nil, liveMPD(t, ast0, 10, 5), tc.held, time.Now())

			got := d.Accept(nil, tc.after, tc.held, time.Now())
			if id := got.Periods[0].ID; id != tc.want {
				t.Errorf("period = %q, want %q", id, tc.want)
			}
			if live := d.Live(); live != got {
				t.Errorf("Live() = %p, want what Accept returned, %p", live, got)
			}
		})
	}
}

// Accept names the gateway periods on a copy: the origin MPD it was given
// keeps its own Period IDs, and every Accept returns a new MPD.
func TestAcceptLeavesTheOriginMPDUntouched(t *testing.T) {
	d := NewDescription("", "ch", storedPeriods(t, "p0", "p0.r1"))
	p := liveMPD(t, ast0, 1, 6)

	first := d.Accept(nil, p, nil, time.Now())
	second := d.Accept(nil, p, nil, time.Now())

	if id := p.Periods[0].ID; id != "p0" {
		t.Errorf("origin MPD's period renamed to %q", id)
	}
	if id := first.Periods[0].ID; id != "p0.r1" {
		t.Errorf("accepted period = %q, want p0.r1", id)
	}
	if first == second {
		t.Error("two Accepts returned the same MPD")
	}
	if first.Periods[0].AdaptationSets[0] != p.Periods[0].AdaptationSets[0] {
		t.Error("the accepted MPD does not share the origin's AdaptationSets")
	}
}

// A period's origin MPD is saved when the period is first seen and again when
// the origin changes what it lists, and not on every MPD (ADR-0008).
func TestAcceptRewritesAPeriodCopyOnlyWhenItsContentsChange(t *testing.T) {
	dataDir := t.TempDir()
	d := NewDescription(dataDir, "ch", storedPeriods(t))
	path := store.PeriodOriginMPDPath(dataDir, "ch", "p0")

	p, raw := periodsMPD(t, []string{"p0"}, "v0")
	d.Accept(raw, p, nil, time.Now())
	if saved, err := os.ReadFile(path); err != nil || !bytes.Equal(saved, raw) {
		t.Fatalf("first MPD's copy = %q, %v; want the MPD", saved, err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	p, raw = periodsMPD(t, []string{"p0"}, "v0")
	d.Accept(raw, p, nil, time.Now())
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an unchanged period's copy was rewritten (stat: %v)", err)
	}

	p, raw = periodsMPD(t, []string{"p0"}, "v0", "v1")
	d.Accept(raw, p, nil, time.Now())
	if saved, err := os.ReadFile(path); err != nil || !bytes.Equal(saved, raw) {
		t.Errorf("after a representation was added the copy = %q, %v; want the new MPD", saved, err)
	}
}

// A restored description names each origin period as the latest generation
// the index holds, and writes nothing.
func TestRestoreDescriptionResumesTheLatestGeneration(t *testing.T) {
	dataDir := t.TempDir()
	_, raw := periodsMPD(t, []string{"p0"})
	if err := store.Write(store.ChannelOriginMPDPath(dataDir, "ch"), raw); err != nil {
		t.Fatal(err)
	}

	d, err := RestoreDescription(dataDir, "ch", storedPeriods(t, "p0", "p0.r1"))
	if err != nil {
		t.Fatal(err)
	}
	if id := d.Live().Periods[0].ID; id != "p0.r1" {
		t.Errorf("restored period = %q, want p0.r1", id)
	}
	if _, err := os.Stat(store.PeriodsDir(dataDir, "ch")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("restore wrote under the periods directory (stat: %v)", err)
	}

	if _, err := RestoreDescription(t.TempDir(), "ch", nil); err == nil {
		t.Error("restoring without a saved origin MPD succeeded")
	}
}

// What Persist saves, RestoreDescription reads back as the same description.
func TestPersistThenRestoreRoundTrips(t *testing.T) {
	dataDir := t.TempDir()
	ci := storedPeriods(t, "a", "b")
	d := NewDescription(dataDir, "ch", ci)
	if err := d.Persist(); err == nil {
		t.Error("Persist before any MPD succeeded")
	}
	p, raw := periodsMPD(t, []string{"a", "b"})
	d.Accept(raw, p, nil, time.Now())

	if err := d.Persist(); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreDescription(dataDir, "ch", ci)
	if err != nil {
		t.Fatal(err)
	}
	if saved, _ := os.ReadFile(store.ChannelOriginMPDPath(dataDir, "ch")); !bytes.Equal(saved, raw) {
		t.Errorf("persisted %q, want the accepted MPD", saved)
	}
	if err := restored.Persist(); err != nil {
		t.Errorf("persisting a restored description: %v", err)
	}
	var got []string
	for _, period := range restored.Live().Periods {
		got = append(got, period.ID+":"+period.AdaptationSets[0].Representations[0].ID)
	}
	if strings.Join(got, " ") != "a:v-a b:v-b" {
		t.Errorf("restored periods = %v, want a:v-a b:v-b", got)
	}
}

// VOD describes each stored period from the copy saved in its directory,
// falls back to the last MPD's period of the same origin Period ID, and
// leaves out, with a warning, a period it can describe neither way.
func TestDescriptionVODDescribesEveryStoredPeriod(t *testing.T) {
	for _, tc := range []struct {
		name      string
		final     []string // gateway periods the origin's last MPD lists
		stored    []string // periods the VOD index holds
		saved     []string // periods with a saved origin MPD listing them
		want      string   // period ID: representation ID, in order
		wantWarns int
	}{
		{name: "all listed", final: []string{"a", "b"}, stored: []string{"a", "b"}, want: "a:v-a b:v-b"},
		{name: "rolled off, saved", final: []string{"b"}, stored: []string{"a", "b"}, saved: []string{"a"}, want: "a:v-a b:v-b"},
		{name: "restart, saved", final: []string{"a.r1"}, stored: []string{"a", "a.r1"}, saved: []string{"a"}, want: "a:v-a a.r1:v-a"},
		{name: "restart, not saved", final: []string{"a.r1"}, stored: []string{"a", "a.r1"}, want: "a:v-a a.r1:v-a"},
		{name: "rolled off, not saved", final: []string{"b"}, stored: []string{"a", "b"}, want: "b:v-b", wantWarns: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			// A saved copy, like the origin's last MPD, holds the origin's
			// own Period IDs; Accept names the latter's as the index does.
			for _, id := range tc.saved {
				_, raw := periodsMPD(t, []string{index.OriginPeriodID(id)})
				if err := store.Write(store.PeriodOriginMPDPath(dataDir, "ch", id), raw); err != nil {
					t.Fatal(err)
				}
			}
			var origin []string
			for _, id := range tc.final {
				origin = append(origin, index.OriginPeriodID(id))
			}
			final, _ := periodsMPD(t, origin)
			ci := storedPeriods(t, tc.stored...)
			d := NewDescription(dataDir, "ch", ci)
			live := d.Accept(nil, final, nil, time.Now())
			before := len(live.Periods)

			got, warnings := d.VOD(ci.Snapshot())

			var desc []string
			for _, p := range got.Periods {
				desc = append(desc, p.ID+":"+p.AdaptationSets[0].Representations[0].ID)
			}
			if strings.Join(desc, " ") != tc.want {
				t.Errorf("periods = %v, want %s", desc, tc.want)
			}
			if len(warnings) != tc.wantWarns {
				t.Errorf("warnings = %q, want %d", warnings, tc.wantWarns)
			}
			if d.Live() != live || len(live.Periods) != before {
				t.Errorf("Live was modified: %d periods, had %d", len(live.Periods), before)
			}
		})
	}
}
