package channel

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/store"
)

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
