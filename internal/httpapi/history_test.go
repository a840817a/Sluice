package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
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

// The admin form has no inherit choice: it sends the gateway default's own
// mode and limits, as /admin/api/disk spells them. That body must run the
// channel under exactly what a create without history does, to the second and
// the byte.
func TestFormHistoryBodyMatchesInheriting(t *testing.T) {
	for _, tc := range []struct {
		name string
		def  config.HistoryConfig
		want string
	}{
		{"all", config.HistoryConfig{History: config.HistoryAll}, `{"mode":"all"}`},
		{"limited both", config.HistoryConfig{History: config.HistoryLimited, MaxAge: "168h", MaxBytes: "500GiB"},
			`{"mode":"limited","max_age_seconds":604800,"max_bytes":536870912000}`},
		{"limited age only", config.HistoryConfig{History: config.HistoryLimited, MaxAge: "90m"}, `{"mode":"limited","max_age_seconds":5400}`},
		{"limited bytes only", config.HistoryConfig{History: config.HistoryLimited, MaxBytes: "1536MiB"}, `{"mode":"limited","max_bytes":1610612736}`},
		{"window", config.HistoryConfig{History: config.HistoryWindow}, `{"mode":"window"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, err := config.ParseHistory("store.", tc.def)
			if err != nil {
				t.Fatal(err)
			}
			f := newFixture(t, withConfig(func(c *config.Config) { c.Store.HistoryConfig = def }))
			// What the form reads, and sends: history_default of the disk answer.
			var disk struct {
				Default struct {
					History string `json:"history"`
					Age     string `json:"history_max_age"`
					Bytes   string `json:"history_max_bytes"`
				} `json:"history_default"`
			}
			if err := json.Unmarshal(f.admin(http.MethodGet, "/admin/api/disk", nil).Body.Bytes(), &disk); err != nil {
				t.Fatal(err)
			}
			form := map[string]string{"id": "explicit", "source_url": "http://127.0.0.1:1/a.mpd", "history": disk.Default.History}
			if disk.Default.History == "limited" {
				if disk.Default.Age != "" {
					form["history_max_age"] = disk.Default.Age
				}
				if disk.Default.Bytes != "" {
					form["history_max_bytes"] = disk.Default.Bytes
				}
			}
			for _, body := range []map[string]string{
				{"id": "inherit", "source_url": "http://127.0.0.1:1/a.mpd"},
				form,
			} {
				if w := f.admin(http.MethodPost, "/admin/api/channels", body); w.Code != http.StatusCreated {
					t.Fatalf("create %s: %d %s", body["id"], w.Code, w.Body)
				}
			}
			infos := decode[map[string]ch.ChannelInfo](t, f.admin(http.MethodGet, "/admin/api/channels", nil))
			effective := func(id string) string {
				raw, _ := json.Marshal(infos[id].Status.History)
				return string(raw)
			}
			if got := effective("inherit"); got != tc.want {
				t.Errorf("inheriting channel runs under %s, want %s", got, tc.want)
			}
			if got := effective("explicit"); got != tc.want {
				t.Errorf("the form's body runs under %s, want %s", got, tc.want)
			}
			if infos["inherit"].Config.History != "" || infos["explicit"].Config.History != string(tc.def.History) {
				t.Errorf("stored: inherit %q, explicit %q", infos["inherit"].Config.History, infos["explicit"].Config.History)
			}
		})
	}
}
