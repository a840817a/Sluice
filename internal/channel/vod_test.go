package channel

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/index"
	"github.com/a840817a/sluice/internal/store"
)

// servedSegments counts the segments rt serves.
func servedSegments(rt *channelRuntime) int {
	n := 0
	rt.ActiveIndex().Snapshot().ForEachRep(func(_ index.RepRef, published []index.SegmentState) {
		n += len(published)
	})
	return n
}

// The four ways a channel comes to serve its VOD all leave it serving the
// whole of what is on disk, described by a VOD MPD, with what failed in
// status and progress that never counts more stored than the total.
func TestVODPathsServeWhatIsOnDisk(t *testing.T) {
	// The clear fixture's video and audio, as the A/V barrier publishes
	// them: the audio's fifth segment has no video beside it.
	const wantServed = 8
	ctx := context.Background()
	whole := func(d string) { seedClearPeriod(t, d, "ch", "p") }
	tests := []struct {
		name string
		// vod brings channel "ch" up as a VOD over the clear fixture, by one
		// path, and returns its runtime and data directory.
		vod func(t *testing.T) (*channelRuntime, string)
		// wantManifest: the path saves manifest.mpd.
		wantManifest bool
	}{
		{
			name: "first publication",
			vod: func(t *testing.T) (*channelRuntime, string) {
				m := managerForTransition(t)
				dataDir := m.gwCfg.Store.DataDir
				if err := m.store.Put("ch", Config{}); err != nil {
					t.Fatal(err)
				}
				rt := registerRuntime(t, m, "ch", ModeLive)
				if from, ok := rt.modes.Claim(claimManual); !ok {
					t.Fatalf("claim refused from %s", from)
				}
				whole(dataDir)
				// Ingest counted what it stored.
				ingested, err := rebuildVODIndex(dataDir, "ch", rt.Config())
				if err != nil {
					t.Fatal(err)
				}
				rt.Progress.SeedStored(storedSegments(ingested))
				if got, _ := m.publishVOD(ctx, rt, publishFirst); got != vodCompleted {
					t.Fatalf("outcome = %v, want completed", got)
				}
				return rt, dataDir
			},
			wantManifest: true,
		},
		{
			name: "restore in a fresh runtime",
			vod: func(t *testing.T) (*channelRuntime, string) {
				_, rt, dataDir := vodChannel(t, "ch", whole)
				return rt, dataDir
			},
		},
		{
			name: "republish after a new segment on disk",
			vod: func(t *testing.T) (*channelRuntime, string) {
				var seg, aside string
				m, rt, dataDir := vodChannel(t, "ch", func(d string) {
					whole(d)
					seg = exportLoc(d, "ch", "p", clearReps[0]).SegmentPath(uint64(clearReps[0].segments), store.ExtFMP4)
					aside = filepath.Join(t.TempDir(), "aside")
					if err := os.Rename(seg, aside); err != nil {
						t.Fatal(err)
					}
				})
				if n := servedSegments(rt); n >= wantServed {
					t.Fatalf("restored VOD serves %d segments before the last arrived", n)
				}
				if err := os.Rename(aside, seg); err != nil {
					t.Fatal(err)
				}
				if got, whole := m.publishVOD(ctx, rt, publishRefetched); got != vodCompleted || !whole {
					t.Fatalf("outcome = %v, whole = %v; want completed and whole", got, whole)
				}
				return rt, dataDir
			},
			wantManifest: true,
		},
		{
			name: "rewrite after a conversion",
			vod: func(t *testing.T) (*channelRuntime, string) {
				m, rt, dataDir := vodChannel(t, "ch", whole)
				if got, _ := m.publishVOD(ctx, rt, publishConverted); got != vodCompleted {
					t.Fatalf("outcome = %v, want completed", got)
				}
				return rt, dataDir
			},
			wantManifest: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, dataDir := tt.vod(t)
			if rt.Mode() != ModeVOD {
				t.Fatalf("mode = %v, want VOD", rt.Mode())
			}
			if n := servedSegments(rt); n != wantServed {
				t.Errorf("serves %d segments, want %d", n, wantServed)
			}
			if rt.vod.mpd() == nil {
				t.Error("no VOD MPD")
			}
			status := buildStatus(rt)
			if len(status.VODWarnings) != 0 {
				t.Errorf("vod_warnings = %q, want none", status.VODWarnings)
			}
			if p := status.Progress; p == nil || !p.TotalKnown || p.SegmentsStored > p.TotalSegments {
				t.Errorf("progress = %+v, want a known total at or above what is stored", p)
			}
			_, err := os.Stat(filepath.Join(store.ChannelDir(dataDir, "ch"), vodManifestFile))
			if saved := err == nil; saved != tt.wantManifest {
				t.Errorf("manifest.mpd saved = %v, want %v", saved, tt.wantManifest)
			}
		})
	}
}

// hasWarning reports whether one of warnings contains want.
func hasWarning(warnings []string, want string) bool {
	return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, want) })
}

// blockOriginMPD puts a directory where channel id's origin MPD is saved, so
// saving it fails, and returns what removes the block.
func blockOriginMPD(t *testing.T, dataDir, id string) (unblock func()) {
	t.Helper()
	path := store.ChannelOriginMPDPath(dataDir, id)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
}

// A republish saves the DASH manifests again, so what status says about
// them is what the republish found (ADR-0004): a failure the transition
// reported is gone once the republish saved the file, and a failure of the
// republish itself is reported. What the transition reported about its own
// steps stays.
func TestRepublishReplacesManifestWarnings(t *testing.T) {
	m, rt, _ := claimedRuntime(t)
	dataDir := m.gwCfg.Store.DataDir
	seedClearPeriod(t, dataDir, rt.ID, "p")

	unblock := blockOriginMPD(t, dataDir, rt.ID)
	if got := newVODTransition(m, rt).Run(context.Background()); got != vodCompleted {
		t.Fatalf("outcome = %v, want completed", got)
	}
	first := buildStatus(rt).VODWarnings
	if !hasWarning(first, "write origin MPD") || !hasWarning(first, "persist VOD state") {
		t.Fatalf("transition vod_warnings = %q, want the origin MPD and the VOD state not saved", first)
	}

	unblock()
	if _, whole := m.publishVOD(context.Background(), rt, publishRefetched); !whole {
		t.Error("republish with the origin MPD saved: not whole")
	}
	got := buildStatus(rt).VODWarnings
	if hasWarning(got, "write origin MPD") {
		t.Errorf("vod_warnings after a republish saved the origin MPD = %q, want its failure gone", got)
	}
	if !hasWarning(got, "persist VOD state") {
		t.Errorf("vod_warnings after republish = %q, want the transition's own warning kept", got)
	}

	blockOriginMPD(t, dataDir, rt.ID)
	if _, whole := m.publishVOD(context.Background(), rt, publishRefetched); whole {
		t.Error("republish with the origin MPD not saved: whole")
	}
	if got := buildStatus(rt).VODWarnings; !hasWarning(got, "write origin MPD") {
		t.Errorf("vod_warnings after a republish failed to save the origin MPD = %q, want it named", got)
	}
}

// A VOD restored at start names in status the periods its DASH manifests
// leave out, as the transition does (ADR-0008).
func TestRestoredVODReportsPeriodsLeftOut(t *testing.T) {
	_, rt, _ := vodChannel(t, "ch", func(dataDir string) {
		// q's media is stored, but no origin MPD describes it: its own copy
		// is gone and the channel's last MPD lists only p.
		seedClearPeriod(t, dataDir, "ch", "q")
		if err := os.Remove(store.PeriodOriginMPDPath(dataDir, "ch", "q")); err != nil {
			t.Fatal(err)
		}
		seedClearPeriod(t, dataDir, "ch", "p")
	})
	if rt.Mode() != ModeVOD {
		t.Fatalf("mode = %v, want VOD", rt.Mode())
	}
	if got := buildStatus(rt).VODWarnings; !hasWarning(got, "period q left out of the DASH manifests") {
		t.Errorf("vod_warnings = %q, want period q named", got)
	}
}
