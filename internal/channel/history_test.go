package channel

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gocfg "github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/errkind"
	"github.com/a840817a/sluice/internal/pipeline"
)

// Every way a channel's history fields can be wrong names the field at fault
// and one of three codes.
func TestValidateHistory(t *testing.T) {
	const url = "http://example.com/live.mpd"
	cases := []struct {
		name        string
		cfg         Config
		field, code string // empty: valid
	}{
		{name: "inherit", cfg: Config{}},
		{name: "all", cfg: Config{History: "all"}},
		{name: "window", cfg: Config{History: "window"}},
		{name: "limited age", cfg: Config{History: "limited", HistoryMaxAge: "168h"}},
		{name: "limited bytes", cfg: Config{History: "limited", HistoryMaxBytes: "500GiB"}},
		{name: "limited both", cfg: Config{History: "limited", HistoryMaxAge: "1h", HistoryMaxBytes: "1GiB"}},
		{name: "unknown mode", cfg: Config{History: "forever"}, field: "history", code: "invalid_value"},
		{name: "limited without a limit", cfg: Config{History: "limited"}, field: "history", code: "required"},
		{name: "limited with zero limits", cfg: Config{History: "limited", HistoryMaxAge: "0", HistoryMaxBytes: "0B"},
			field: "history", code: "required"},
		{name: "zero limits under all", cfg: Config{History: "all", HistoryMaxAge: "0", HistoryMaxBytes: "0"}},
		{name: "zero limits under window", cfg: Config{History: "window", HistoryMaxAge: "0s", HistoryMaxBytes: "0B"}},
		{name: "zero limits under inherit", cfg: Config{HistoryMaxAge: "0", HistoryMaxBytes: "0"}},
		{name: "garbage age under all", cfg: Config{History: "all", HistoryMaxAge: "7d"}, field: "history_max_age", code: "invalid_value"},
		{name: "bad duration", cfg: Config{History: "limited", HistoryMaxAge: "7d"}, field: "history_max_age", code: "invalid_value"},
		{name: "negative duration", cfg: Config{History: "limited", HistoryMaxAge: "-1h"}, field: "history_max_age", code: "invalid_value"},
		{name: "bad size", cfg: Config{History: "limited", HistoryMaxBytes: "lots"}, field: "history_max_bytes", code: "invalid_value"},
		{name: "age under all", cfg: Config{History: "all", HistoryMaxAge: "1h"}, field: "history_max_age", code: "not_applicable"},
		{name: "bytes under window", cfg: Config{History: "window", HistoryMaxBytes: "1GiB"}, field: "history_max_bytes", code: "not_applicable"},
		{name: "age under inherit", cfg: Config{HistoryMaxAge: "1h"}, field: "history_max_age", code: "not_applicable"},
		{name: "bytes under inherit", cfg: Config{HistoryMaxBytes: "1GiB"}, field: "history_max_bytes", code: "not_applicable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.SourceURL = url
			for what, err := range map[string]error{
				"create": validateCreate(tc.cfg),
				"edit":   validateOperatorFields(tc.cfg),
			} {
				if tc.field == "" {
					if err != nil {
						t.Errorf("%s: %v, want valid", what, err)
					}
					continue
				}
				e, ok := errkind.As(err)
				if !ok || e.Kind != errkind.Invalid || e.Field != tc.field || e.Code != tc.code {
					t.Errorf("%s: %+v (%v), want invalid %s on %s", what, e, err, tc.code, tc.field)
				}
			}
		})
	}
}

// EffectiveHistory is the gateway's block when the channel sets no mode, and
// the channel's own three values when it does, never a mix of the two.
func TestEffectiveHistory(t *testing.T) {
	def, err := gocfg.ParseHistory("store.", gocfg.HistoryConfig{
		History: gocfg.HistoryLimited, MaxAge: "24h", MaxBytes: "10GiB"})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("inherit", func(t *testing.T) {
		if got := (Config{}).EffectiveHistory(def); got != def {
			t.Errorf("got %+v, want the default %+v", got, def)
		}
	})
	t.Run("override takes its own limits and none of the default's", func(t *testing.T) {
		got := Config{History: "limited", HistoryMaxAge: "1h"}.EffectiveHistory(def)
		if got.History != gocfg.HistoryLimited || got.MaxAgeDuration.Hours() != 1 || got.MaxBytes != "" || got.MaxBytesValue != 0 {
			t.Errorf("got %+v, want limited with 1h and no byte limit", got)
		}
	})
	t.Run("override to window drops the default's limits", func(t *testing.T) {
		got := Config{History: "window"}.EffectiveHistory(def)
		if got.History != gocfg.HistoryWindow || got.MaxAge != "" || got.MaxAgeDuration != 0 || got.MaxBytesValue != 0 {
			t.Errorf("got %+v, want a bare window", got)
		}
	})
	// A value nobody can read never resolves to a mode that deletes, whatever
	// the default is.
	window, err := gocfg.ParseHistory("store.", gocfg.HistoryConfig{History: gocfg.HistoryWindow})
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]gocfg.HistoryConfig{"limited": def, "window": window} {
		t.Run("an unparsable own value is all under a "+name+" default", func(t *testing.T) {
			for _, c := range []Config{
				{History: "bogus"},
				{History: "limited", HistoryMaxAge: "7d"},
				{History: "limited", HistoryMaxBytes: "lots"},
				{History: "window", HistoryMaxAge: "1h"},
			} {
				if got := c.EffectiveHistory(d); got != (gocfg.HistoryConfig{History: gocfg.HistoryAll}) {
					t.Errorf("%+v: got %+v, want all with no limits", c, got)
				}
			}
		})
	}
}

// A channel whose stored history does not parse runs as all, and its launch
// warns, naming the channel.
func TestUnparsableStoredHistoryRunsAsAllAndWarns(t *testing.T) {
	for _, mode := range []gocfg.HistoryMode{gocfg.HistoryLimited, gocfg.HistoryWindow} {
		t.Run(string(mode), func(t *testing.T) {
			var logs lockedBuffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			gw := configForTest(t)
			h, err := gocfg.ParseHistory("store.", gocfg.HistoryConfig{History: mode, MaxAge: map[bool]string{true: "1h"}[mode == gocfg.HistoryLimited]})
			if err != nil {
				t.Fatal(err)
			}
			gw.Store.HistoryConfig = h
			m := newTestManager(t, gw)
			t.Cleanup(m.StopAll)
			cfg := deadChannel()
			cfg.History, cfg.HistoryMaxAge = "limited", "7d"
			rt, err := m.startForTest(context.Background(), "odd", cfg)
			if err != nil {
				t.Fatal(err)
			}
			if rt.history.History != gocfg.HistoryAll || rt.history.MaxAgeDuration != 0 {
				t.Errorf("runtime history %+v, want all", rt.history)
			}
			out := logs.String()
			if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "does not parse") || !strings.Contains(out, "id=odd") {
				t.Errorf("no warning naming the channel:\n%s", out)
			}
		})
	}
}

// Each history field is its own restart rule, compared parsed.
func TestHistoryRestartRules(t *testing.T) {
	lim := func(age, bytes string) Config {
		c := base()
		c.History, c.HistoryMaxAge, c.HistoryMaxBytes = "limited", age, bytes
		return c
	}
	withLimits := func(c Config, age, bytes string) Config {
		c.HistoryMaxAge, c.HistoryMaxBytes = age, bytes
		return c
	}
	cases := []struct {
		name      string
		old, next Config
		live      []string
	}{
		{"mode all to window", withHistory(base(), "all"), withHistory(base(), "window"), []string{"history"}},
		{"inherit to all", base(), withHistory(base(), "all"), []string{"history"}},
		{"age changed", lim("1h", ""), lim("2h", ""), []string{"history_max_age"}},
		{"bytes changed", lim("1h", "1GiB"), lim("1h", "2GiB"), []string{"history_max_bytes"}},
		{"both limits changed", lim("1h", "1GiB"), lim("2h", "2GiB"), []string{"history_max_age", "history_max_bytes"}},
		{"mode and limit", withHistory(base(), "window"), lim("1h", ""), []string{"history", "history_max_age"}},
		{"age respelled", lim("60m", ""), lim("1h", ""), nil},
		{"age zero spellings", lim("0s", "1GiB"), lim("", "1GiB"), nil},
		{"bytes respelled", lim("1h", "1024MiB"), lim("1h", "1GiB"), nil},
		{"bytes zero spellings", lim("1h", "0"), lim("1h", ""), nil},
		{"zero limit under all is no limit", withLimits(withHistory(base(), "all"), "0", "0"), withHistory(base(), "all"), nil},
		{"unchanged", lim("1h", "1GiB"), lim("1h", "1GiB"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := restartRequired(tc.old, tc.next, ModeLive); !slices.Equal(got, tc.live) {
				t.Errorf("live: %v, want %v", got, tc.live)
			}
			// A VOD takes the edit without a restart: its index is already unbounded.
			if got := restartRequired(tc.old, tc.next, ModeVOD); len(got) != 0 {
				t.Errorf("VOD: %v, want none", got)
			}
		})
	}
}

func withHistory(c Config, mode string) Config { c.History = mode; return c }

// The rules hold through UpdateConfig on a running channel: an edit that
// changes a limit restarts it and says which field, a re-spelling does not.
func TestUpdateConfigHistoryRestarts(t *testing.T) {
	m := newTestManager(t, configForTest(t))
	t.Cleanup(m.StopAll)
	ctx := context.Background()
	cfg := deadChannel()
	if _, err := m.startForTest(ctx, "c", cfg); err != nil {
		t.Fatal(err)
	}
	edit := func(mutate func(*Config)) UpdateResult {
		t.Helper()
		stored, _ := m.store.Get("c")
		mutate(&stored)
		res, err := m.UpdateConfig(ctx, "c", stored)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := edit(func(c *Config) { c.History, c.HistoryMaxAge = "limited", "60m" })
	if !res.Restarted || !slices.Equal(res.RestartFields, []string{"history", "history_max_age"}) {
		t.Errorf("to limited 60m: %+v", res)
	}
	if res = edit(func(c *Config) { c.HistoryMaxAge, c.HistoryMaxBytes = "1h", "0" }); res.Restarted {
		t.Errorf("re-spelled limits restarted: %+v", res)
	}
	res = edit(func(c *Config) { c.HistoryMaxBytes = "1GiB" })
	if !res.Restarted || !slices.Equal(res.RestartFields, []string{"history_max_bytes"}) {
		t.Errorf("bytes added: %+v", res)
	}
	res = edit(func(c *Config) { c.History, c.HistoryMaxAge, c.HistoryMaxBytes = "window", "", "" })
	if !res.Restarted || !slices.Equal(res.RestartFields, []string{"history", "history_max_age", "history_max_bytes"}) {
		t.Errorf("to window: %+v", res)
	}
	if got := m.running("c").history.History; got != gocfg.HistoryWindow {
		t.Errorf("restarted runtime's history %q, want window", got)
	}
}

// A channel with no history of its own under a gateway window serves the
// window's depth and reports window; its raw value is never what is read.
func TestInheritedWindowIsServedAndReported(t *testing.T) {
	gw := configForTest(t)
	gw.Store.History = gocfg.HistoryWindow
	gw.Store.Cleanup = gocfg.CleanupOnExpire
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	ctx := context.Background()
	for id, cfg := range map[string]Config{
		"inherits": deadChannel(),
		"all":      withHistory(deadChannel(), "all"),
		"limited":  {SourceURL: deadChannel().SourceURL, SourceType: SourceHLS, Enabled: true, History: "limited", HistoryMaxAge: "1h"},
	} {
		if _, err := m.startForTest(ctx, id, cfg); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]struct {
		keepAll bool
		status  string
	}{
		"inherits": {false, `{"mode":"window"}`},
		"all":      {true, `{"mode":"all"}`},
		"limited":  {true, `{"mode":"limited","max_age_seconds":3600}`},
	} {
		rt := m.running(id)
		if got := rt.Serving().Channel.KeepAll; got != want.keepAll {
			t.Errorf("%s: KeepAll %v, want %v", id, got, want.keepAll)
		}
		info, _ := m.Channel(id)
		raw, _ := json.Marshal(info.Status.History)
		if string(raw) != want.status {
			t.Errorf("%s: status.history %s, want %s", id, raw, want.status)
		}
	}
	// The pipeline's retention follows: the inheriting channel's index is
	// bounded and deletes what it ages out, the others keep everything.
	if ret := pipeline.Retention(channelGatewayConfig(gw, deadChannel())); !ret.Bounded || !ret.DeleteExpired {
		t.Errorf("inheriting channel retention %+v, want bounded and deleting", ret)
	}
	if ret := pipeline.Retention(channelGatewayConfig(gw, withHistory(deadChannel(), "all"))); ret.Bounded {
		t.Errorf("history all retention %+v, want unbounded", ret)
	}
}

// A stopped channel and a VOD report their stored history resolved against the
// default, limits as seconds and bytes.
func TestStatusHistoryShapes(t *testing.T) {
	gw := configForTest(t)
	h, err := gocfg.ParseHistory("store.", gocfg.HistoryConfig{History: gocfg.HistoryLimited, MaxAge: "168h", MaxBytes: "500GiB"})
	if err != nil {
		t.Fatal(err)
	}
	gw.Store.HistoryConfig = h
	m := newTestManager(t, gw)
	for id, cfg := range map[string]Config{
		"inherit": {SourceURL: "http://o/a.mpd"},
		"window":  {SourceURL: "http://o/b.mpd", History: "window"},
		"bytes":   {SourceURL: "http://o/c.mpd", History: "limited", HistoryMaxBytes: "1GiB"},
		"vod":     {SourceURL: "http://o/d.mpd", IsVOD: true, History: "all"},
	} {
		if err := m.store.Put(id, cfg); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{
		"inherit": `{"mode":"limited","max_age_seconds":604800,"max_bytes":536870912000}`,
		"window":  `{"mode":"window"}`,
		"bytes":   `{"mode":"limited","max_bytes":1073741824}`,
		"vod":     `{"mode":"all"}`,
	}
	for id, w := range want {
		info, ok := m.Channel(id)
		if !ok {
			t.Fatal(id)
		}
		raw, _ := json.Marshal(info.Status.History)
		if string(raw) != w {
			t.Errorf("%s: %s, want %s", id, raw, w)
		}
	}
	if got := m.HistoryDefault(); got.MaxAge != "168h" || got.MaxBytes != "500GiB" || got.History != gocfg.HistoryLimited {
		t.Errorf("HistoryDefault %+v", got)
	}
}

// A stored keep_all_segments is read as if it were not there: the file loads,
// nothing is logged, and the channel resolves to the gateway's default history.
func TestStoreIgnoresRetiredKeepAllSegments(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	path := filepath.Join(t.TempDir(), "channels.json")
	body := `{
		"off":{"source_url":"http://o/a.mpd","keep_all_segments":false},
		"on":{"source_url":"http://o/b.mpd","keep_all_segments":true}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "keep_all_segments") {
		t.Errorf("the load logged the retired key:\n%s", logs.String())
	}
	limited, err := gocfg.ParseHistory("store.", gocfg.HistoryConfig{History: gocfg.HistoryLimited, MaxAge: "2h"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		def  gocfg.HistoryConfig
		want gocfg.HistoryConfig
	}{
		{"all", gocfg.HistoryConfig{History: gocfg.HistoryAll}, gocfg.HistoryConfig{History: gocfg.HistoryAll}},
		{"limited", limited, limited},
		{"window", gocfg.HistoryConfig{History: gocfg.HistoryWindow}, gocfg.HistoryConfig{History: gocfg.HistoryWindow}},
	} {
		gw := configForTest(t)
		gw.Store.HistoryConfig = tc.def
		for _, id := range []string{"off", "on"} {
			cfg, ok := s.Get(id)
			if !ok {
				t.Fatalf("%s not loaded", id)
			}
			if cfg.History != "" {
				t.Errorf("%s: the retired key leaked into history: %+v", id, cfg)
			}
			if got := resolveHistory(gw, cfg); got != tc.want {
				t.Errorf("default %s, channel %s: history %+v, want %+v", tc.name, id, got, tc.want)
			}
		}
	}
}

// Moving a running channel from inherit to an explicit history equal to the
// gateway default changes nothing it runs under, so it does not restart; one
// that differs from the default does.
func TestInheritToTheDefaultDoesNotRestart(t *testing.T) {
	gw := configForTest(t)
	h, err := gocfg.ParseHistory("store.", gocfg.HistoryConfig{History: gocfg.HistoryLimited, MaxAge: "24h"})
	if err != nil {
		t.Fatal(err)
	}
	gw.Store.HistoryConfig = h
	m := newTestManager(t, gw)
	t.Cleanup(m.StopAll)
	ctx := context.Background()
	if _, err := m.startForTest(ctx, "c", deadChannel()); err != nil {
		t.Fatal(err)
	}
	edit := func(mutate func(*Config)) UpdateResult {
		t.Helper()
		stored, _ := m.store.Get("c")
		mutate(&stored)
		res, err := m.UpdateConfig(ctx, "c", stored)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	before := m.running("c")
	if res := edit(func(c *Config) { c.History, c.HistoryMaxAge = "limited", "1440m" }); res.Restarted {
		t.Errorf("inherit to the default's own values restarted: %+v", res)
	}
	if m.running("c") != before {
		t.Error("the runtime was replaced")
	}
	if res := edit(func(c *Config) { c.History, c.HistoryMaxAge = "", "" }); res.Restarted {
		t.Errorf("back to inherit restarted: %+v", res)
	}
	res := edit(func(c *Config) { c.History, c.HistoryMaxAge = "limited", "12h" })
	if !res.Restarted || !slices.Equal(res.RestartFields, []string{"history_max_age"}) {
		t.Errorf("inherit to a different age: %+v", res)
	}
	res = edit(func(c *Config) { c.History, c.HistoryMaxAge = "all", "" })
	if !res.Restarted || !slices.Equal(res.RestartFields, []string{"history", "history_max_age"}) {
		t.Errorf("to all: %+v", res)
	}
}

// status.history.max_age_seconds is whole seconds rounded up, so a limit
// under one second is never reported as unset.
func TestHistoryStatusMaxAgeRoundsUp(t *testing.T) {
	for _, tc := range []struct {
		age  string
		want int64 // 0: left out
	}{
		{"500ms", 1}, {"1ns", 1}, {"1s", 1}, {"1001ms", 2}, {"90m", 5400}, {"168h", 604800},
	} {
		h, err := gocfg.ParseHistory("", gocfg.HistoryConfig{History: gocfg.HistoryLimited, MaxAge: tc.age})
		if err != nil {
			t.Fatalf("%s: %v", tc.age, err)
		}
		got := historyStatus(h).MaxAgeSeconds
		if got == nil {
			t.Errorf("%s: max_age_seconds left out, want %d", tc.age, tc.want)
		} else if *got != tc.want {
			t.Errorf("%s: max_age_seconds = %d, want %d", tc.age, *got, tc.want)
		}
	}
	h, _ := gocfg.ParseHistory("", gocfg.HistoryConfig{History: gocfg.HistoryLimited, MaxBytes: "1GiB"})
	if got := historyStatus(h).MaxAgeSeconds; got != nil {
		t.Errorf("no age limit: max_age_seconds = %d, want left out", *got)
	}
}
