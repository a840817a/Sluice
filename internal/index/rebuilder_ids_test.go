package index

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/a840817a/sluice/internal/store"
)

// The rebuild reads period and representation IDs back from the directories
// the store named after them (ADR-0006): encoded names decode to the origin
// ID, and a name the store never writes is no representation (ADR-0012).
func TestRebuildReadsIDsBackFromDirectoryNames(t *testing.T) {
	dataDir := t.TempDir()
	put := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, store.InitFileName), minimalInit(90000), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "1.m4s"), minimalFMP4(0), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Written through the store: IDs a raw path join would drop or resolve.
	put(filepath.Dir(store.RepLocation{DataDir: dataDir, ChannelID: "ch", PeriodID: "", MediaType: "video", ASID: "0", RepID: "v0"}.InitPath()))
	put(filepath.Dir(store.RepLocation{DataDir: dataDir, ChannelID: "ch", PeriodID: "..", MediaType: "video", ASID: "0", RepID: "a/b"}.InitPath()))
	// Raw IDs as directory names, as before the encoding: "p 1" encodes to
	// another name, and "~YQ" is "a" encoded, which the store writes as "a".
	put(filepath.Join(dataDir, "ch", "periods", "p 1", "video_0", "r:1"))
	put(filepath.Join(dataDir, "ch", "periods", "~YQ", "video_0", "v0"))

	ci := NewChannelIndex(PublishAVBarrier, Retention{})
	if err := RebuildFromDiskWithCapacity(ci, dataDir, "ch", 120); err != nil {
		t.Fatalf("RebuildFromDiskWithCapacity: %v", err)
	}
	for _, want := range []struct{ period, rep string }{{"", "v0"}, {"..", "a/b"}} {
		if rep := ci.FindRep(want.period, "0", want.rep); rep == nil || len(rep.Published()) != 1 {
			t.Errorf("representation %q of period %q not rebuilt; periods: %q", want.rep, want.period, ci.PeriodIDs())
		}
	}
	if got := ci.PeriodIDs(); len(got) != 2 {
		t.Errorf("periods %q, want only the two the store wrote", got)
	}
}
