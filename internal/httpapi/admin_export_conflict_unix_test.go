//go:build unix

package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/export"
)

// TestExportConflictsOverHTTP keeps an Export running by turning one of the
// stored video segments into a named pipe: reading it blocks until the test
// opens the other end. While it runs, restoring to live, restarting and an
// edit that restarts the channel are 409, and the Export cannot be deleted.
func TestExportConflictsOverHTTP(t *testing.T) {
	f := newExportFixture(t)
	matches, _ := filepath.Glob(filepath.Join(f.DataDir, "c", "periods", "*", "video_*", "v", "2.m4s"))
	if len(matches) != 1 {
		t.Fatalf("stored segment 2 of v: %v", matches)
	}
	fifo := matches[0]
	original, err := os.ReadFile(fifo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(fifo); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("no named pipes here: %v", err)
	}

	w := f.admin(http.MethodPost, "/admin/api/channels/c/exports", fullSelection)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	job := decode[export.Job](t, w)
	f.waitStatus("c", "the export to run", func(st ch.ChannelStatus) bool {
		return st.Export != nil && st.Export.ID == job.ID && st.Export.State == export.StateRunning
	})

	for _, c := range []struct {
		name, method, path string
		body               any
	}{
		{"restore", http.MethodPost, "/admin/api/channels/c/restore-to-live", nil},
		{"restart", http.MethodPost, "/admin/api/channels/c/restart", nil},
		{"update with a restart", http.MethodPut, "/admin/api/channels/c",
			map[string]any{"source_url": "http://127.0.0.1:1/m.mpd", "source_type": ch.SourceHLS}},
		{"delete export", http.MethodDelete, "/admin/api/exports/" + job.ID, nil},
		{"file", http.MethodGet, "/admin/api/exports/" + job.ID + "/file", nil},
	} {
		if w := f.admin(c.method, c.path, c.body); w.Code != http.StatusConflict {
			t.Errorf("%s while exporting = %d %s, want 409", c.name, w.Code, w.Body.String())
		}
	}
	// An edit that applies in place goes through.
	if w := f.admin(http.MethodPut, "/admin/api/channels/c", map[string]any{"source_url": "http://127.0.0.1:1/m.mpd", "title": "renamed"}); w.Code != http.StatusOK {
		t.Errorf("hot edit while exporting = %d %s", w.Code, w.Body.String())
	}

	// Cancel is accepted; the pipe is then released.
	if w := f.admin(http.MethodPost, "/admin/api/exports/"+job.ID+"/cancel", nil); w.Code != http.StatusAccepted {
		t.Fatalf("cancel = %d %s", w.Code, w.Body.String())
	}
	// Cancel does not reach a read blocked on the pipe: release it until the
	// Export ends.
	stopReleasing := releaseFIFO(t, fifo)
	j := f.waitExport(job.ID)
	stopReleasing()
	if j.State != export.StateCanceled {
		t.Fatalf("job = %+v %+v", j, j.Error)
	}
	if w := f.admin(http.MethodPost, "/admin/api/exports/"+job.ID+"/cancel", nil); w.Code != http.StatusConflict {
		t.Fatalf("cancelling an ended export = %d", w.Code)
	}
	// Restarting rebuilds the index from disk, which would block on the pipe.
	if err := os.Remove(fifo); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fifo, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if w := f.admin(http.MethodPost, "/admin/api/channels/c/restart", nil); w.Code != http.StatusOK {
		t.Fatalf("restart after the export = %d %s", w.Code, w.Body.String())
	}
}

// A file that is there but cannot be opened is not a missing one: the
// download is refused, and the Export stays completed, so it works again
// once the file can be read.
func TestDownloadOfAnUnreadableExportLeavesItCompleted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a file of any mode")
	}
	f := newExportFixture(t)
	job := completedExport(t, f)
	path := filepath.Join(f.DataDir, "c", "exports", job.ID+".mp4")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}

	w := f.admin(http.MethodGet, "/admin/api/exports/"+job.ID+"/file", nil)
	if body := decode[errorBody](t, w); w.Code != http.StatusNotFound || body.Code != "export_file_missing" {
		t.Fatalf("download = %d %s", w.Code, w.Body.String())
	}
	if got := decode[export.Job](t, f.admin(http.MethodGet, "/admin/api/exports/"+job.ID, nil)); got.State != export.StateCompleted || got.Error != nil {
		t.Fatalf("the export after the download = %+v %+v", got, got.Error)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if w = f.admin(http.MethodGet, "/admin/api/exports/"+job.ID+"/file", nil); w.Code != http.StatusOK || int64(w.Body.Len()) != job.SizeBytes {
		t.Fatalf("download once readable = %d, %d bytes of %d", w.Code, w.Body.Len(), job.SizeBytes)
	}
}
