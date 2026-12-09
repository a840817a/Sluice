package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
)

// The history fields over the wire: a bad one names the field and code, a good
// one is stored as sent and reported back, resolved, in the status.
func TestChannelHistoryOverHTTP(t *testing.T) {
	f := newFixture(t)
	post := func(id string, history, age, bytes string) *reply {
		w := f.admin(http.MethodPost, "/admin/api/channels", map[string]string{
			"id": id, "source_url": "http://127.0.0.1:1/a.mpd", "history": history,
			"history_max_age": age, "history_max_bytes": bytes,
		})
		var body struct {
			Code  string `json:"code"`
			Field string `json:"field"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return &reply{status: w.Code, code: body.Code, field: body.Field}
	}
	for _, tc := range []struct {
		name               string
		history, age, size string
		status             int
		field, code        string
	}{
		{"unknown mode", "forever", "", "", 400, "history", "invalid_value"},
		{"limited needs a limit", "limited", "", "", 400, "history", "required"},
		{"bad age", "limited", "7d", "", 400, "history_max_age", "invalid_value"},
		{"limit under window", "window", "", "1GiB", 400, "history_max_bytes", "not_applicable"},
		{"limit under inherit", "", "1h", "", 400, "history_max_age", "not_applicable"},
	} {
		got := post("bad", tc.history, tc.age, tc.size)
		if got.status != tc.status || got.field != tc.field || got.code != tc.code {
			t.Errorf("%s: %+v, want %d %s %s", tc.name, got, tc.status, tc.field, tc.code)
		}
	}
	if got := post("ok", "limited", "1h", "2GiB"); got.status != http.StatusCreated {
		t.Fatalf("a valid limited channel: %+v", got)
	}
	w := f.admin(http.MethodGet, "/admin/api/channels", nil)
	info := decode[map[string]ch.ChannelInfo](t, w)["ok"]
	if c := info.Config; c.History != "limited" || c.HistoryMaxAge != "1h" || c.HistoryMaxBytes != "2GiB" {
		t.Errorf("stored config %+v", c.Config)
	}
	raw, _ := json.Marshal(info.Status.History)
	if string(raw) != `{"mode":"limited","max_age_seconds":3600,"max_bytes":2147483648}` {
		t.Errorf("status.history = %s", raw)
	}
}

type reply struct {
	status      int
	code, field string
}
