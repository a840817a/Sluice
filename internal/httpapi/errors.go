package httpapi

import (
	"errors"
	"net/http"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/errkind"
	"github.com/a840817a/sluice/internal/export"
)

// errorBody is the JSON body of every error answer from the admin API.
type errorBody struct {
	Error   string          `json:"error"`
	Code    string          `json:"code"`
	Field   string          `json:"field,omitempty"`
	Item    int             `json:"item,omitempty"`
	Reasons []export.Reason `json:"reasons,omitempty"`
	Holes   []export.Hole   `json:"holes,omitempty"`
}

// writeError answers err. Its status comes from the errkind.Kind the error
// carries; an error that carries none is the server's fault (500). A refused
// Export is a 409, or a 507 when only disk space is short, and lists why.
func writeError(w http.ResponseWriter, err error) {
	var rej *ch.ExportRejected
	if errors.As(err, &rej) {
		status := http.StatusConflict
		if rej.DiskOnly() {
			status = http.StatusInsufficientStorage
		}
		writeJSON(w, status, errorBody{
			Error: rej.Error(), Code: "export_rejected",
			Reasons: rej.Preflight.Reasons, Holes: rej.Preflight.Holes,
		})
		return
	}
	body := errorBody{Error: err.Error(), Code: "internal"}
	if e, ok := errkind.As(err); ok {
		body.Code, body.Field, body.Item = e.Code, e.Field, e.Item
	}
	writeJSON(w, statusOf(errkind.KindOf(err)), body)
}

func statusOf(k errkind.Kind) int {
	switch k {
	case errkind.Invalid:
		return http.StatusBadRequest
	case errkind.Unauthorized:
		return http.StatusUnauthorized
	case errkind.NotFound:
		return http.StatusNotFound
	case errkind.Conflict:
		return http.StatusConflict
	case errkind.Unavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}
