package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"time"

	"github.com/a840817a/sluice/internal/errkind"
	"github.com/a840817a/sluice/internal/export"
	"github.com/go-chi/chi/v5"
)

// decodeSelection reads a selection from the body. An empty body is the
// empty selection, which preflight takes to mean the default.
func decodeSelection(r *http.Request) (export.Selection, error) {
	var sel export.Selection
	err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(&sel)
	if err == io.EOF {
		return sel, nil
	}
	return sel, err
}

// handleExportPreflight says whether a selection can be exported, what the
// options are and what it would cost. A selection that cannot be exported is
// still a 200.
//
// POST /admin/api/channels/{channelID}/exports/preflight
func (a *AdminServer) handleExportPreflight(w http.ResponseWriter, r *http.Request) {
	sel, err := decodeSelection(r)
	if err != nil {
		writeError(w, errkind.New(errkind.Invalid, "invalid_request", "invalid JSON: "+err.Error()))
		return
	}
	p, err := a.manager.PreflightExport(chi.URLParam(r, "channelID"), sel)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// handleStartExport queues an Export: 202 with the job, 409 with the
// reasons it cannot be exported, or 507 when only the disk is short.
//
// POST /admin/api/channels/{channelID}/exports
func (a *AdminServer) handleStartExport(w http.ResponseWriter, r *http.Request) {
	sel, err := decodeSelection(r)
	if err != nil {
		writeError(w, errkind.New(errkind.Invalid, "invalid_request", "invalid JSON: "+err.Error()))
		return
	}
	if sel.VideoRep == "" {
		writeError(w, errkind.New(errkind.Invalid, "invalid_request", "video_rep is required"))
		return
	}
	job, err := a.manager.StartExport(chi.URLParam(r, "channelID"), sel)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

// handleListExports lists Exports, newest first; ?channel= limits them to
// one channel.
//
// GET /admin/api/exports
func (a *AdminServer) handleListExports(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.manager.Exports().List(r.URL.Query().Get("channel")))
}

// handleGetExport returns one Export.
//
// GET /admin/api/exports/{exportID}
func (a *AdminServer) handleGetExport(w http.ResponseWriter, r *http.Request) {
	job, ok := a.manager.Exports().Get(chi.URLParam(r, "exportID"))
	if !ok {
		writeError(w, export.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

// handleCancelExport cancels a queued or running Export. It answers 202 with
// the job as it is: a running one ends a moment later.
//
// POST /admin/api/exports/{exportID}/cancel
func (a *AdminServer) handleCancelExport(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "exportID")
	if err := a.manager.Exports().Cancel(id); err != nil {
		writeError(w, err)
		return
	}
	job, _ := a.manager.Exports().Get(id)
	writeJSON(w, http.StatusAccepted, job)
}

// handleDeleteExport deletes an ended Export and its file.
//
// DELETE /admin/api/exports/{exportID}
func (a *AdminServer) handleDeleteExport(w http.ResponseWriter, r *http.Request) {
	if err := a.manager.Exports().Delete(chi.URLParam(r, "exportID")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleExportFile downloads a completed Export, with Range support.
//
// GET /admin/api/exports/{exportID}/file
func (a *AdminServer) handleExportFile(w http.ResponseWriter, r *http.Request) {
	path, job, err := a.manager.Exports().File(chi.URLParam(r, "exportID"))
	if err != nil {
		if job.State != "" { // only ErrNoFile comes with the job
			err = fmt.Errorf("%w (state %s)", err, job.State)
		}
		writeError(w, err)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, errkind.New(errkind.NotFound, "export_file_missing", "export file not found"))
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		writeError(w, err)
		return
	}
	// The server's WriteTimeout would cut a large file off mid-download.
	// Not every writer can clear it (a test recorder); that is fine.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("ETag", `"`+job.ID+`"`)
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": export.SafeFilename(job.Filename)}))
	h.Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, job.Filename, fi.ModTime(), f)
}
