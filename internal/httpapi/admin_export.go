package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/export"
	"github.com/go-chi/chi/v5"
)

// exportRefusal is the body of a 409 or 507 answer to a refused Export.
type exportRefusal struct {
	Error   string          `json:"error"`
	Reasons []export.Reason `json:"reasons"`
	Holes   []export.Hole   `json:"holes,omitempty"`
}

// decodeSelection reads a selection from the body. An empty body is the
// empty selection, which preflight takes to mean the default.
func decodeSelection(r *http.Request) (export.Selection, error) {
	var sel export.Selection
	err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(&sel)
	if errors.Is(err, io.EOF) {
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
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	p, err := a.manager.PreflightExport(chi.URLParam(r, "channelID"), sel)
	if err != nil {
		writeErr(w, http.StatusNotFound, "channel not found")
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
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if sel.VideoRep == "" {
		writeErr(w, http.StatusBadRequest, "video_rep is required")
		return
	}
	job, err := a.manager.StartExport(chi.URLParam(r, "channelID"), sel)
	var rej *ch.ExportRejected
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, job)
	case errors.Is(err, ch.ErrChannelNotFound):
		writeErr(w, http.StatusNotFound, "channel not found")
	case errors.As(err, &rej):
		code := http.StatusConflict
		if rej.DiskOnly() {
			code = http.StatusInsufficientStorage
		}
		writeJSON(w, code, exportRefusal{Error: rej.Error(), Reasons: rej.Preflight.Reasons, Holes: rej.Preflight.Holes})
	case errors.Is(err, export.ErrClosed):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// handleListExports lists Exports, newest first; ?channel= limits them to
// one channel.
//
// GET /admin/api/exports
func (a *AdminServer) handleListExports(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.manager.ListExports(r.URL.Query().Get("channel")))
}

// handleGetExport returns one Export.
//
// GET /admin/api/exports/{exportID}
func (a *AdminServer) handleGetExport(w http.ResponseWriter, r *http.Request) {
	job, ok := a.manager.GetExport(chi.URLParam(r, "exportID"))
	if !ok {
		writeErr(w, http.StatusNotFound, "export not found")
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
	switch err := a.manager.CancelExport(id); {
	case err == nil:
		job, _ := a.manager.GetExport(id)
		writeJSON(w, http.StatusAccepted, job)
	case errors.Is(err, export.ErrNotFound):
		writeErr(w, http.StatusNotFound, "export not found")
	case errors.Is(err, export.ErrNotActive):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// handleDeleteExport deletes an ended Export and its file.
//
// DELETE /admin/api/exports/{exportID}
func (a *AdminServer) handleDeleteExport(w http.ResponseWriter, r *http.Request) {
	switch err := a.manager.DeleteExport(chi.URLParam(r, "exportID")); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, export.ErrNotFound):
		writeErr(w, http.StatusNotFound, "export not found")
	case errors.Is(err, export.ErrActive):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

// handleExportFile downloads a completed Export, with Range support.
//
// GET /admin/api/exports/{exportID}/file
func (a *AdminServer) handleExportFile(w http.ResponseWriter, r *http.Request) {
	path, job, err := a.manager.ExportFile(chi.URLParam(r, "exportID"))
	switch {
	case errors.Is(err, export.ErrNotFound):
		writeErr(w, http.StatusNotFound, "export not found")
		return
	case errors.Is(err, export.ErrNoFile):
		writeErr(w, http.StatusConflict, "export has no file (state "+job.State+")")
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "export file not found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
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
