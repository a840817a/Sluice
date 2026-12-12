package dashdecrypt

import (
	"bytes"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/a840817a/sluice/internal/cenc"
	"github.com/a840817a/sluice/internal/queue"
)

// logLines captures what the package logs while t runs, one line each.
func logLines(t *testing.T) func() []string {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []string {
		var out []string
		for _, l := range strings.Split(logs.String(), "\n") {
			if strings.Contains(l, "safety cap") {
				out = append(out, l)
			}
		}
		return out
	}
}

// withholdRep withholds segments from..to of representation rep of v0's
// AdaptationSet in r, for want of missingKey.
func withholdRep(t *testing.T, r *Registry, rep string, from, to uint64) {
	t.Helper()
	kids := []cenc.KID{mustKey(t, missingKey).KID}
	for n := from; n <= to; n++ {
		task := segTask(n)
		task.RepID = rep
		r.withhold(task, nil, kids)
	}
}

func storeSegment(r *Registry, rep string, n uint64) {
	task := segTask(n)
	task.RepID = rep
	r.SegmentStored(task, func(string) (float64, bool) { return 0, false })
}

func wantLine(t *testing.T, line string, level string, parts ...string) {
	t.Helper()
	for _, p := range append([]string{"level=" + level}, parts...) {
		if !strings.Contains(line, p) {
			t.Errorf("log line lacks %q:\n%s", p, line)
		}
	}
}

// A record kept at its cap by a stalled live edge drops a segment for each
// one withheld: it warns once when it first drops, not for each.
func TestWithheldCapWarnsOncePerEpisode(t *testing.T) {
	lines := logLines(t)
	r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 5)
	withholdN(t, r, 1, 100)
	got := lines()
	if len(got) != 1 {
		t.Fatalf("100 segments withheld at cap 5 logged %d lines about the cap, want 1:\n%s", len(got), strings.Join(got, "\n"))
	}
	wantLine(t, got[0], "WARN", "channel=c", "period=p0", "as=0", "rep=v0", "dropped=1", "first=1", "last=1", "cap=5")
	if got := recorded(r); !slices.Equal(got, []uint64{96, 97, 98, 99, 100}) {
		t.Errorf("recorded %v, want the last 5", got)
	}
}

// The episode ends when the record is under its cap again, with one line
// that counts what it dropped; a later excess warns again and counts anew.
func TestWithheldCapEpisodeEndsAndRestarts(t *testing.T) {
	lines := logLines(t)
	r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 5)
	withholdN(t, r, 1, 20) // drops 1..15
	storeSegment(r, "v0", 20)
	got := lines()
	if len(got) != 2 {
		t.Fatalf("logged %d lines after the first episode, want 2:\n%s", len(got), strings.Join(got, "\n"))
	}
	wantLine(t, got[1], "INFO", "channel=c", "period=p0", "as=0", "rep=v0", "dropped=15", "first=1", "last=15", "cap=5")

	// 16..19 are recorded: 21..40 fill the cap and drop 16..19 and 21..35.
	withholdN(t, r, 21, 40)
	got = lines()
	if len(got) != 3 {
		t.Fatalf("logged %d lines after the second excess began, want 3:\n%s", len(got), strings.Join(got, "\n"))
	}
	wantLine(t, got[2], "WARN", "rep=v0", "dropped=1", "first=16", "last=16", "cap=5")
	storeSegment(r, "v0", 40)
	got = lines()
	if len(got) != 4 {
		t.Fatalf("logged %d lines after the second episode, want 4:\n%s", len(got), strings.Join(got, "\n"))
	}
	wantLine(t, got[3], "INFO", "dropped=19", "first=16", "last=35")
}

// An entry that leaves while the record stays at its cap, or a record that
// was not over it, ends nothing; the others each end it by their way
// out: a trim of the window, a refetch, and the record emptied.
func TestWithheldCapEpisodeEnds(t *testing.T) {
	over := func(t *testing.T) (*Registry, func() []string) {
		lines := logLines(t)
		r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 5)
		withholdN(t, r, 1, 10)
		return r, lines
	}
	t.Run("stored", func(t *testing.T) {
		r, lines := over(t)
		storeSegment(r, "v0", 10)
		if got := lines(); len(got) != 2 {
			t.Errorf("logged %d lines, want the warning and the ending:\n%s", len(got), strings.Join(got, "\n"))
		}
	})
	t.Run("a stored segment that is not recorded", func(t *testing.T) {
		r, lines := over(t)
		storeSegment(r, "v0", 3)
		if got := lines(); len(got) != 1 {
			t.Errorf("logged %d lines, want the warning only:\n%s", len(got), strings.Join(got, "\n"))
		}
	})
	t.Run("back at the cap, not under it", func(t *testing.T) {
		r, lines := over(t)
		putTimed(t, r, ASKey{"p0", "0"}, "v0", 11) // a record loaded over the cap
		storeSegment(r, "v0", 11)
		if got := lines(); len(got) != 1 {
			t.Fatalf("logged %d lines with the record at its cap, want the warning only:\n%s", len(got), strings.Join(got, "\n"))
		}
		storeSegment(r, "v0", 10)
		if got := lines(); len(got) != 2 {
			t.Errorf("logged %d lines with the record under its cap, want 2:\n%s", len(got), strings.Join(got, "\n"))
		}
	})
	t.Run("trimmed", func(t *testing.T) {
		r, lines := over(t)
		r.Trimmed(func(string) (float64, bool) { return math.Inf(1), true })
		got := lines()
		if len(got) != 2 {
			t.Fatalf("logged %d lines, want the warning and the ending:\n%s", len(got), strings.Join(got, "\n"))
		}
		wantLine(t, got[1], "INFO", "dropped=5", "first=1", "last=5")
	})
	t.Run("refetched", func(t *testing.T) {
		r, lines := over(t)
		done := []*queue.SegmentTask{segTask(9), segTask(10)}
		r.mu.Lock()
		r.dropLocked(done)
		r.mu.Unlock()
		if got := lines(); len(got) != 2 {
			t.Errorf("logged %d lines, want the warning and the ending:\n%s", len(got), strings.Join(got, "\n"))
		}
	})
}

// A record that never dropped anything for its cap has no episode to end:
// entries that leave it, by a store, a trim or a refetch, log nothing.
func TestWithheldUnderCapEndsNothing(t *testing.T) {
	for name, leave := range map[string]func(r *Registry){
		"stored":  func(r *Registry) { storeSegment(r, "v0", 3) },
		"trimmed": func(r *Registry) { r.Trimmed(func(string) (float64, bool) { return math.Inf(1), true }) },
		"refetched": func(r *Registry) {
			r.mu.Lock()
			r.dropLocked([]*queue.SegmentTask{segTask(2), segTask(3)})
			r.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			lines := logLines(t)
			r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 5)
			withholdN(t, r, 1, 3)
			before := len(recorded(r))
			leave(r)
			if len(recorded(r)) >= before {
				t.Fatalf("recorded %v: nothing left the record", recorded(r))
			}
			if got := lines(); len(got) != 0 {
				t.Errorf("a record that never dropped logged:\n%s", strings.Join(got, "\n"))
			}
		})
	}
}

// Representations and registries keep their own episodes.
func TestWithheldCapEpisodesAreNotShared(t *testing.T) {
	lines := logLines(t)
	r := bounded(decryptedVideo(t, t.TempDir(), videoKey), 5)
	withholdRep(t, r, "v0", 1, 20)
	withholdRep(t, r, "v1", 1, 20)
	withholdRep(t, r, "v0", 21, 40)
	withholdRep(t, r, "v1", 21, 40)
	got := lines()
	if len(got) != 2 || !strings.Contains(got[0]+got[1], "rep=v0") || !strings.Contains(got[0]+got[1], "rep=v1") {
		t.Errorf("two representations logged:\n%s\nwant one warning each", strings.Join(got, "\n"))
	}
	storeSegment(r, "v1", 40)
	if got := lines(); len(got) != 3 || !strings.Contains(got[2], "rep=v1") {
		t.Errorf("ending v1's episode logged:\n%s", strings.Join(got, "\n"))
	}

	other := bounded(decryptedVideo(t, t.TempDir(), videoKey), 5)
	withholdRep(t, other, "v0", 1, 20)
	if got := lines(); len(got) != 4 {
		t.Errorf("a second registry's first excess logged %d lines in all, want 4:\n%s", len(got), strings.Join(got, "\n"))
	}
}

// Without a cap (history all or limited) nothing is dropped or logged,
// however many are withheld.
func TestWithheldNoCapNoLine(t *testing.T) {
	lines := logLines(t)
	r := decryptedVideo(t, t.TempDir(), videoKey)
	withholdN(t, r, 1, 100)
	storeSegment(r, "v0", 100)
	if got := lines(); len(got) != 0 {
		t.Errorf("an uncapped record logged:\n%s", strings.Join(got, "\n"))
	}
	if n := len(recorded(r)); n != 99 {
		t.Errorf("recorded %d, want 99", n)
	}
}

// The cap episode is not on disk: decrypt.json after an episode is byte for
// byte what a registry that never dropped writes for the same entries,
// whatever the episode kept in memory, and a registry loaded from it starts
// no episode.
func TestWithheldCapEpisodeIsNotPersisted(t *testing.T) {
	stateOf := func(dir string) []byte {
		raw, err := os.ReadFile(filepath.Join(v0Loc(dir).ASDir(), StateFileName))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	dir := t.TempDir()
	r := bounded(storedVideo(t, dir, videoKey), 5)
	withholdN(t, r, 1, 100)
	r.Flush()
	if r.records[ASKey{"p0", "0"}]["v0"].over.dropped != 95 {
		t.Fatal("no episode to persist")
	}
	plainDir := t.TempDir()
	plain := storedVideo(t, plainDir, videoKey)
	withholdN(t, plain, 96, 100)
	plain.Flush()
	if got, want := stateOf(dir), stateOf(plainDir); !bytes.Equal(got, want) {
		t.Errorf("decrypt.json after an episode differs from one without:\n%s\n%s", got, want)
	}

	lines := logLines(t)
	loaded := bounded(loadedRegistry(t, dir, videoKey), 5)
	withholdN(t, loaded, 101, 104)
	if got := lines(); len(got) != 1 {
		t.Errorf("a restarted registry logged %d lines on its first drop, want 1:\n%s", len(got), strings.Join(got, "\n"))
	}
}
