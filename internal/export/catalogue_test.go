package export

import (
	"os"
	"testing"
	"time"
)

// Deleting a channel detaches its Exports while an operator may delete one
// of them: a detach that marked the Export before the delete must not write
// its metadata back after it.
func TestDeleteBetweenDetachMarkAndWriteStaysDeleted(t *testing.T) {
	dir := t.TempDir()
	c := newCatalogue(dir)
	j := Job{ID: "00000000-0000-4000-8000-000000000001", ChannelID: "c", State: StateCompleted, Selection: sel("v"), CreatedAt: time.Now()}
	if err := c.persist(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.filePath(j), []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.recover(nil); err != nil {
		t.Fatal(err)
	}
	changed := c.orphanChannel("c")
	if err := c.remove(j.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.persistAll(changed); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.metaPath(j)); !os.IsNotExist(err) {
		t.Fatalf("the deleted Export's metadata is back: %v", err)
	}
}

// An Export of a channel deleted by a gateway that died before it stored
// the mark is detached by the next Recover, on disk too, and is no
// channel's latest.
func TestRecoverOrphansExportsOfMissingChannels(t *testing.T) {
	dir := t.TempDir()
	c := newCatalogue(dir)
	const (
		kept = "00000000-0000-4000-8000-000000000001"
		gone = "00000000-0000-4000-8000-000000000002"
	)
	for _, j := range []Job{
		{ID: kept, ChannelID: "c", State: StateFailed, Selection: sel("v"), CreatedAt: time.Now()},
		{ID: gone, ChannelID: "gone", State: StateFailed, Selection: sel("v"), CreatedAt: time.Now()},
	} {
		if err := c.persist(j); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.recover(func(id string) bool { return id == "c" }); err != nil {
		t.Fatal(err)
	}
	if j, _ := c.get(kept); j.Orphaned {
		t.Fatal("the Export of an existing channel was detached")
	}
	if l, ok := c.latestOf("c"); !ok || l.ID != kept {
		t.Fatalf("latest of c = %+v, %v", l, ok)
	}
	if j, ok := c.get(gone); !ok || !j.Orphaned {
		t.Fatalf("the Export of a missing channel = %+v, %v; want it listed and orphaned", j, ok)
	}
	if _, ok := c.latestOf("gone"); ok {
		t.Fatal("an orphaned Export is still its channel's latest")
	}
	c2 := newCatalogue(dir)
	if err := c2.recover(nil); err != nil {
		t.Fatal(err)
	}
	if j, _ := c2.get(gone); !j.Orphaned {
		t.Fatal("the orphan mark was not stored")
	}
}

// A channel's latest Export is its newest one not orphaned, whichever way
// the catalogue got there.
func TestCatalogueLatest(t *testing.T) {
	const (
		a = "00000000-0000-4000-8000-00000000000a"
		b = "00000000-0000-4000-8000-00000000000b"
		x = "00000000-0000-4000-8000-00000000000c"
		y = "00000000-0000-4000-8000-00000000000d"
	)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	job := func(id, channel string, minute int, orphaned bool) Job {
		return Job{ID: id, ChannelID: channel, State: StateCompleted, Selection: sel("v"),
			CreatedAt: t0.Add(time.Duration(minute) * time.Minute), Orphaned: orphaned}
	}
	add := func(c *catalogue, j Job) {
		c.mu.Lock()
		c.addLocked(&entry{job: j})
		c.mu.Unlock()
	}
	remove := func(t *testing.T, c *catalogue, id string) {
		t.Helper()
		if err := c.remove(id); err != nil {
			t.Fatal(err)
		}
	}
	recoverFrom := func(t *testing.T, c *catalogue, jobs ...Job) {
		t.Helper()
		for _, j := range jobs {
			if err := c.persist(j); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.recover(nil); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		build func(t *testing.T, c *catalogue)
		want  string // "" for none
	}{
		{"none", func(*testing.T, *catalogue) {}, ""},
		{"after add", func(_ *testing.T, c *catalogue) {
			add(c, job(a, "c", 1, false))
			add(c, job(b, "c", 2, false))
			add(c, job(x, "other", 3, false))
		}, b},
		{"after orphaning", func(_ *testing.T, c *catalogue) {
			add(c, job(a, "c", 1, false))
			add(c, job(x, "other", 2, false))
			c.orphanChannel("c")
		}, ""},
		{"after orphaning, a new channel's add", func(_ *testing.T, c *catalogue) {
			add(c, job(a, "c", 1, false))
			c.orphanChannel("c")
			add(c, job(b, "c", 2, false))
		}, b},
		{"after removing the latest", func(t *testing.T, c *catalogue) {
			add(c, job(a, "c", 1, false))
			add(c, job(x, "other", 3, false))
			add(c, job(b, "c", 2, false))
			remove(t, c, b)
		}, a},
		{"after removing the latest, an orphaned newer one is skipped", func(t *testing.T, c *catalogue) {
			add(c, job(y, "c", 3, false))
			c.orphanChannel("c")
			add(c, job(a, "c", 1, false))
			add(c, job(b, "c", 2, false))
			remove(t, c, b)
		}, a},
		{"after removing the only one", func(t *testing.T, c *catalogue) {
			add(c, job(a, "c", 1, false))
			remove(t, c, a)
		}, ""},
		{"after removing another one", func(t *testing.T, c *catalogue) {
			add(c, job(a, "c", 1, false))
			add(c, job(b, "c", 2, false))
			remove(t, c, a)
		}, b},
		{"after recover", func(t *testing.T, c *catalogue) {
			recoverFrom(t, c, job(a, "c", 1, false), job(b, "c", 2, false), job(x, "other", 3, false))
		}, b},
		{"after recover, an orphaned newer one is skipped", func(t *testing.T, c *catalogue) {
			recoverFrom(t, c, job(a, "c", 1, false), job(b, "c", 2, false), job(y, "c", 3, true))
		}, b},
		{"after recover, all orphaned", func(t *testing.T, c *catalogue) {
			recoverFrom(t, c, job(a, "c", 1, true), job(x, "other", 2, false))
		}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newCatalogue(t.TempDir())
			tc.build(t, c)
			l, ok := c.latestOf("c")
			if tc.want == "" {
				if ok {
					t.Fatalf("latest = %s, want none", l.ID)
				}
				return
			}
			if !ok || l.ID != tc.want {
				t.Fatalf("latest = %q (%v), want %s", l.ID, ok, tc.want)
			}
		})
	}
}
