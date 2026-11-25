package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/errkind"
	"github.com/a840817a/sluice/internal/export"
)

func TestWriteErrorMapsEveryKind(t *testing.T) {
	rejected := func(reasons ...export.Reason) error {
		return fmt.Errorf("start: %w", &export.RejectedError{Preflight: export.Preflight{
			Reasons: reasons,
			Holes:   []export.Hole{{RepID: "v", PeriodID: "p0", Count: 2}},
		}})
	}
	for _, tc := range []struct {
		name        string
		err         error
		status      int
		code        string
		msg         string
		field       string
		item        int
		wantReasons int
		wantHoles   int
	}{
		{name: "invalid", err: errkind.New(errkind.Invalid, "bad", "bad input"), status: 400, code: "bad", msg: "bad input"},
		{name: "unauthorized", err: errkind.New(errkind.Unauthorized, "unauthorized", "unauthorized"), status: 401, code: "unauthorized", msg: "unauthorized"},
		{name: "not found", err: errkind.New(errkind.NotFound, "gone", "gone"), status: 404, code: "gone", msg: "gone"},
		{name: "conflict", err: errkind.New(errkind.Conflict, "busy", "busy"), status: 409, code: "busy", msg: "busy"},
		{name: "unavailable", err: errkind.New(errkind.Unavailable, "closed", "closed"), status: 503, code: "closed", msg: "closed"},
		{name: "internal kind", err: errkind.New(errkind.Internal, "purge_incomplete", "half"), status: 500, code: "purge_incomplete", msg: "half"},
		{name: "plain error", err: errors.New("disk on fire"), status: 500, code: "internal", msg: "disk on fire"},
		{name: "wrapped keeps the wrapper's text", err: fmt.Errorf("%w: %q", ch.ErrChannelNotFound, "c1"), status: 404, code: "channel_not_found", msg: `channel not found: "c1"`},
		{name: "field and item", err: errkind.Field(errkind.Invalid, "bad_key", "content_keys", 3, "bad key"), status: 400, code: "bad_key", msg: "bad key", field: "content_keys", item: 3},
		{name: "export rejected", err: rejected(export.Reason{Code: "x"}, export.Reason{Code: export.CodeDiskInsufficient}),
			status: 409, code: "export_rejected", wantReasons: 2, wantHoles: 1},
		{name: "export rejected for disk only", err: rejected(export.Reason{Code: export.CodeDiskInsufficient}),
			status: 507, code: "export_rejected", wantReasons: 1, wantHoles: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeError(w, tc.err)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %s)", w.Code, tc.status, w.Body.String())
			}
			if ct := w.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			var body struct {
				Error   string          `json:"error"`
				Code    string          `json:"code"`
				Field   string          `json:"field"`
				Item    int             `json:"item"`
				Reasons []export.Reason `json:"reasons"`
				Holes   []export.Hole   `json:"holes"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q: %v", w.Body.String(), err)
			}
			if body.Code != tc.code {
				t.Errorf("code = %q, want %q", body.Code, tc.code)
			}
			if tc.msg != "" && body.Error != tc.msg {
				t.Errorf("error = %q, want %q", body.Error, tc.msg)
			}
			if body.Error == "" {
				t.Error("error text is empty")
			}
			if body.Field != tc.field || body.Item != tc.item {
				t.Errorf("field, item = %q, %d; want %q, %d", body.Field, body.Item, tc.field, tc.item)
			}
			if len(body.Reasons) != tc.wantReasons || len(body.Holes) != tc.wantHoles {
				t.Errorf("reasons, holes = %d, %d; want %d, %d", len(body.Reasons), len(body.Holes), tc.wantReasons, tc.wantHoles)
			}
		})
	}
}

// The error status of an admin call that reaches a handler's own refusal,
// not a channel's: the body is an invalid_request.
func TestWriteErrorOmitsEmptyFields(t *testing.T) {
	w := httptest.NewRecorder()
	writeError(w, errkind.New(errkind.Invalid, "invalid_request", "invalid JSON"))
	var raw map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"field", "item", "reasons", "holes"} {
		if _, ok := raw[k]; ok {
			t.Errorf("body has %q though it is empty: %s", k, w.Body.String())
		}
	}
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d", w.Code)
	}
}
