package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/mp4mux/mp4muxtest"
)

// newExportFixture is a gateway running a clear DASH channel "c" that reached
// VOD from a test origin serving testdata/cenc/clear.
func newExportFixture(t *testing.T) *fixture {
	t.Helper()
	o := startCENCOrigin(t, "clear", nil)
	f := newFixture(t)
	f.createChannel("c", ch.Config{SourceURL: o.srv.URL + "/manifest.mpd", Enabled: true})
	f.waitMode("c", ch.ModeVOD.String())
	return f
}

// adminWith sends an admin API request with basic auth and the extra
// headers hdr, given as name, value pairs.
func adminWith(f *fixture, method, path string, hdr ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.SetBasicAuth(testAdminUser, testAdminPass)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return f.do(req)
}

var fullSelection = map[string]any{"video_rep": "v", "audio_reps": []string{"a"}}

// TestExportEndToEnd runs the whole feature through the HTTP API on the
// clear fixture and compares the output, sample by sample, with the
// fragments the origin served.
func TestExportEndToEnd(t *testing.T) {
	f := newExportFixture(t)

	w := f.admin(http.MethodPost, "/admin/api/channels/c/exports/preflight", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight = %d %s", w.Code, w.Body.String())
	}
	p := decode[export.Preflight](t, w)
	if !p.Eligible || p.Default.VideoRep != "v" || len(p.Default.AudioReps) != 1 || p.Default.AudioReps[0] != "a" {
		t.Fatalf("preflight = %+v", p)
	}

	w = f.admin(http.MethodPost, "/admin/api/channels/c/exports", p.Default)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	job := decode[export.Job](t, w)
	done := f.waitExport(job.ID)
	if done.State != export.StateCompleted || done.SizeBytes == 0 {
		t.Fatalf("job = %+v %+v", done, done.Error)
	}

	// The channel status carries it, and it is listed.
	st := f.status("c")
	if st.Export == nil || st.Export.ID != job.ID || st.Export.State != export.StateCompleted {
		t.Fatalf("status.export = %+v", st.Export)
	}
	if l := decode[[]export.Job](t, f.admin(http.MethodGet, "/admin/api/exports?channel=c", nil)); len(l) != 1 {
		t.Fatalf("list = %+v", l)
	}
	if l := decode[[]export.Job](t, f.admin(http.MethodGet, "/admin/api/exports?channel=other", nil)); len(l) != 0 {
		t.Fatalf("list of another channel = %+v", l)
	}

	w = f.admin(http.MethodGet, "/admin/api/exports/"+job.ID+"/file", nil)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "video/mp4" || w.Header().Get("ETag") != `"`+job.ID+`"` {
		t.Fatalf("download = %d %v", w.Code, w.Header())
	}
	cd := w.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") || !strings.Contains(cd, "c-"+job.ID[:8]+".mp4") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	out, err := mp4muxtest.Read(w.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(w.Body.Bytes())) != done.SizeBytes || len(out.Tracks) != 2 {
		t.Fatalf("file %d bytes (job says %d), %d tracks", w.Body.Len(), done.SizeBytes, len(out.Tracks))
	}
	for i, rep := range []struct {
		dir     string
		handler string
		segs    int
	}{{"video/avc1", "vide", 4}, {"audio/und/mp4a.40.2", "soun", 5}} {
		init, _ := os.ReadFile(filepath.Join(cencFixtures, "clear", rep.dir, "init.mp4"))
		var segs [][]byte
		for n := 1; n <= rep.segs; n++ {
			b, err := os.ReadFile(filepath.Join(cencFixtures, "clear", rep.dir, fmt.Sprintf("seg-%d.m4s", n)))
			if err != nil {
				t.Fatal(err)
			}
			segs = append(segs, b)
		}
		want, err := mp4muxtest.ReadFragmented(init, segs...)
		if err != nil {
			t.Fatal(err)
		}
		got := out.Tracks[i]
		if got.Handler != rep.handler || len(got.Samples) != len(want.Samples) {
			t.Fatalf("track %d: handler %s, %d samples; want %s, %d", i, got.Handler, len(got.Samples), rep.handler, len(want.Samples))
		}
		for s := range want.Samples {
			g, w := got.Samples[s], want.Samples[s]
			if !bytes.Equal(g.Data, w.Data) || g.Dur != w.Dur || g.Sync != w.Sync || g.CTSOff != w.CTSOff ||
				g.DTS-got.Samples[0].DTS != w.DTS-want.Samples[0].DTS {
				t.Fatalf("track %d sample %d differs (dur %d/%d dts %d/%d sync %v/%v)", i, s, g.Dur, w.Dur,
					g.DTS-got.Samples[0].DTS, w.DTS-want.Samples[0].DTS, g.Sync, w.Sync)
			}
		}
	}

	// Range: a slice of the file, 206.
	w = adminWith(f, http.MethodGet, "/admin/api/exports/"+job.ID+"/file", "Range", "bytes=10-109")
	if w.Code != http.StatusPartialContent || w.Body.Len() != 100 ||
		w.Header().Get("Content-Range") != fmt.Sprintf("bytes 10-109/%d", done.SizeBytes) {
		t.Fatalf("range = %d %v", w.Code, w.Header())
	}
	whole := f.admin(http.MethodGet, "/admin/api/exports/"+job.ID+"/file", nil)
	if !bytes.Equal(w.Body.Bytes(), whole.Body.Bytes()[10:110]) {
		t.Fatal("the range is not that part of the file")
	}
	if w = adminWith(f, http.MethodGet, "/admin/api/exports/"+job.ID+"/file", "If-None-Match", `"`+job.ID+`"`); w.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d", w.Code)
	}

	// Delete removes the file, and the id is gone.
	if w = f.admin(http.MethodDelete, "/admin/api/exports/"+job.ID, nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", w.Code)
	}
	if w = f.admin(http.MethodGet, "/admin/api/exports/"+job.ID+"/file", nil); w.Code != http.StatusNotFound {
		t.Fatalf("file after delete = %d", w.Code)
	}
	if w = f.admin(http.MethodDelete, "/admin/api/exports/"+job.ID, nil); w.Code != http.StatusNotFound {
		t.Fatalf("delete twice = %d", w.Code)
	}
}

// completedExport queues the default Export of channel c and waits for it.
func completedExport(t *testing.T, f *fixture) export.Job {
	t.Helper()
	w := f.admin(http.MethodPost, "/admin/api/channels/c/exports", fullSelection)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	done := f.waitExport(decode[export.Job](t, w).ID)
	if done.State != export.StateCompleted {
		t.Fatalf("job = %+v %+v", done, done.Error)
	}
	return done
}

// A completed Export whose file was removed behind the gateway's back. The
// download that finds out is a 404, and from then on the Export is a failed
// one that says its file is missing, as it would be after a restart.
func TestDownloadOfAnExportWhoseFileIsGoneMakesItFailed(t *testing.T) {
	f := newExportFixture(t)
	job := completedExport(t, f)
	if err := os.Remove(filepath.Join(f.DataDir, "c", "exports", job.ID+".mp4")); err != nil {
		t.Fatal(err)
	}

	w := f.admin(http.MethodGet, "/admin/api/exports/"+job.ID+"/file", nil)
	if body := decode[errorBody](t, w); w.Code != http.StatusNotFound || body.Code != "export_file_missing" || body.Error != "export file not found" {
		t.Fatalf("download = %d %s", w.Code, w.Body.String())
	}
	got := decode[export.Job](t, f.admin(http.MethodGet, "/admin/api/exports/"+job.ID, nil))
	if got.State != export.StateFailed || got.Error == nil || got.Error.Code != export.CodeFileMissing || got.FinishedAt == nil {
		t.Fatalf("the export after the download = %+v %+v", got, got.Error)
	}
	if st := f.status("c"); st.Export == nil || st.Export.State != export.StateFailed {
		t.Fatalf("status.export = %+v", st.Export)
	}
	// It has no file now, like any failed Export, and can be deleted.
	w = f.admin(http.MethodGet, "/admin/api/exports/"+job.ID+"/file", nil)
	if body := decode[errorBody](t, w); w.Code != http.StatusConflict || body.Code != "export_no_file" {
		t.Fatalf("second download = %d %s", w.Code, w.Body.String())
	}
	if w = f.admin(http.MethodDelete, "/admin/api/exports/"+job.ID, nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}
}

func TestExportRequestsAreValidated(t *testing.T) {
	f := newExportFixture(t)
	if w := f.admin(http.MethodPost, "/admin/api/channels/c/exports", map[string]any{"audio_reps": []string{"a"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("no video_rep = %d", w.Code)
	}
	if w := adminWith(f, http.MethodPost, "/admin/api/channels/c/exports/preflight", "Content-Type", "x"); w.Code != http.StatusOK {
		t.Fatalf("an empty body asks for the default: %d", w.Code)
	}
	if w := f.admin(http.MethodPost, "/admin/api/channels/nope/exports/preflight", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown channel = %d", w.Code)
	}
	if w := f.admin(http.MethodPost, "/admin/api/channels/nope/exports", fullSelection); w.Code != http.StatusNotFound {
		t.Fatalf("unknown channel = %d", w.Code)
	}
	// A refusal is a 409 with its reasons, not a job.
	w := f.admin(http.MethodPost, "/admin/api/channels/c/exports", map[string]any{"video_rep": "zzz"})
	if w.Code != http.StatusConflict {
		t.Fatalf("unknown rep = %d %s", w.Code, w.Body.String())
	}
	body := decode[struct {
		Reasons []export.Reason `json:"reasons"`
	}](t, w)
	if len(body.Reasons) == 0 || body.Reasons[0].Code != export.CodeRepUnknown {
		t.Fatalf("reasons = %+v", body.Reasons)
	}
	if l := decode[[]export.Job](t, f.admin(http.MethodGet, "/admin/api/exports", nil)); len(l) != 0 {
		t.Fatalf("a refused export created a job: %+v", l)
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/admin/api/exports/not-a-uuid"},
		{http.MethodGet, "/admin/api/exports/../../etc/passwd/file"},
		{http.MethodGet, "/admin/api/exports/00000000-0000-4000-8000-000000000001/file"},
		{http.MethodPost, "/admin/api/exports/00000000-0000-4000-8000-000000000001/cancel"},
		{http.MethodDelete, "/admin/api/exports/00000000-0000-4000-8000-000000000001"},
	} {
		if w := f.admin(c.method, c.path, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", c.method, c.path, w.Code)
		}
	}
}

func TestExportRoutesRequireAuth(t *testing.T) {
	f := newFixture(t)
	const id = "00000000-0000-4000-8000-000000000001"
	for _, p := range []struct{ method, path string }{
		{http.MethodPost, "/admin/api/channels/c/exports/preflight"},
		{http.MethodPost, "/admin/api/channels/c/exports"},
		{http.MethodGet, "/admin/api/exports"},
		{http.MethodGet, "/admin/api/exports/" + id},
		{http.MethodPost, "/admin/api/exports/" + id + "/cancel"},
		{http.MethodDelete, "/admin/api/exports/" + id},
		{http.MethodGet, "/admin/api/exports/" + id + "/file"},
	} {
		w := f.do(httptest.NewRequest(p.method, p.path, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without credentials = %d, want 401", p.method, p.path, w.Code)
		}
		// A route that is missing falls through to the admin UI's wildcard,
		// which answers 401 without credentials too, and text/plain with
		// them. The export handlers answer JSON.
		if w := f.admin(p.method, p.path, nil); w.Code == http.StatusUnauthorized ||
			w.Code == http.StatusMethodNotAllowed || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
			t.Errorf("%s %s with credentials = %d %q: the route does not exist", p.method, p.path, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

// TestExportDownloadOutlivesWriteTimeout serves a file much larger than the
// socket buffers to a client that reads slowly, from a server whose
// WriteTimeout is shorter than that read. The download must still complete:
// the handler clears the deadline, which only works through the logging
// middleware's writer if that writer unwraps.
func TestExportDownloadOutlivesWriteTimeout(t *testing.T) {
	f := newExportFixture(t)
	// A finished export with a big file, put where Boot's recovery finds it
	// when the gateway starts again.
	const id = "00000000-0000-4000-8000-0000000000aa"
	const size = 96 << 20
	dir := filepath.Join(f.DataDir, "c", "exports")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(dir, id+".mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	file.Close()
	meta, _ := json.Marshal(export.Job{ID: id, ChannelID: "c", State: export.StateCompleted, Filename: "c-big.mp4",
		SizeBytes: size, CreatedAt: time.Now()})
	if err := os.WriteFile(filepath.Join(dir, id+".json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	f = f.reboot()

	var closed atomic.Bool
	srv := &http.Server{Handler: f.router, WriteTimeout: 300 * time.Millisecond,
		ConnState: func(_ net.Conn, s http.ConnState) {
			if s == http.StateClosed {
				closed.Store(true)
			}
		}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/admin/api/exports/"+id+"/file", nil)
	req.SetBasicAuth(testAdminUser, testAdminPass)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	// Three times the WriteTimeout, mid-download: the server must not close
	// the connection on the client that stopped reading.
	stays(t, "the download connection", 900*time.Millisecond, func() bool { return !closed.Load() })
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil || n+4096 != size {
		t.Fatalf("read %d of %d bytes: %v", n+4096, size, err)
	}
}
