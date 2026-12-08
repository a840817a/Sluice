package channel

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/a840817a/sluice/internal/metrics"
)

// recordedLog is one log line the owner wrote.
type recordedLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type logRecorder struct {
	mu   sync.Mutex
	logs []recordedLog
}

func (r *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return r }
func (r *logRecorder) WithGroup(string) slog.Handler            { return r }
func (r *logRecorder) Handle(_ context.Context, rec slog.Record) error {
	l := recordedLog{level: rec.Level, msg: rec.Message, attrs: map[string]any{}}
	rec.Attrs(func(a slog.Attr) bool { l.attrs[a.Key] = a.Value.Any(); return true })
	r.mu.Lock()
	r.logs = append(r.logs, l)
	r.mu.Unlock()
	return nil
}

// take returns the lines written since the last call.
func (r *logRecorder) take() []recordedLog {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.logs
	r.logs = nil
	return out
}

// captureLogs makes the default logger record, until the test ends.
func captureLogs(t *testing.T) *logRecorder {
	t.Helper()
	rec := &logRecorder{}
	old := slog.Default()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(old) })
	return rec
}

// gaugeValue reads a gauge.
func gaugeValue(t *testing.T, g prometheus.Gauge) float64 {
	t.Helper()
	var m dto.Metric
	if err := g.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

var errNoSpace = errors.New("space unknown")

// reading is one reading of the free space and what the owner must say after
// it. level is the level of the one log line it must write, or 0 for none.
type reading struct {
	free  uint64
	fails bool

	state lowSpaceState
	level logLevel
	// freeAttr and thresholdAttr are what the line must carry.
	freeAttr, thresholdAttr uint64
	// msgHas is a part the line's message must contain; checked for failed
	// readings, whose two lines differ only in what they say.
	msgHas string
}

// logLevel is the level of an expected line; its zero value is no line, which
// slog's own levels cannot say, as LevelInfo is 0.
type logLevel int

const (
	noLog logLevel = iota
	warnL
	infoL
)

func (l logLevel) slog() slog.Level {
	if l == warnL {
		return slog.LevelWarn
	}
	return slog.LevelInfo
}

// Every row of the state table, the exact 2 x stop boundary, a failed
// reading, each level off, and the log line of each transition. Warn is 100,
// stop 20, so a hold ends at 40.
func TestLowSpaceHoldStateTable(t *testing.T) {
	const warn, stop = 100, 20
	cases := []struct {
		name       string
		warn, stop uint64
		steps      []reading
	}{
		{"plenty of room changes nothing", warn, stop, []reading{
			{free: 1000, state: lowSpaceOK}, {free: 100, state: lowSpaceOK},
		}},
		{"ok to warn to ok", warn, stop, []reading{
			{free: 99, state: lowSpaceWarn, level: warnL, freeAttr: 99, thresholdAttr: warn},
			{free: 50, state: lowSpaceWarn},
			{free: 21, state: lowSpaceWarn},
			{free: 100, state: lowSpaceOK, level: infoL, freeAttr: 100, thresholdAttr: warn},
		}},
		{"ok straight to held", warn, stop, []reading{
			{free: 19, state: lowSpaceHeld, level: warnL, freeAttr: 19, thresholdAttr: stop},
		}},
		{"warn to held", warn, stop, []reading{
			{free: 50, state: lowSpaceWarn, level: warnL, freeAttr: 50, thresholdAttr: warn},
			{free: 19, state: lowSpaceHeld, level: warnL, freeAttr: 19, thresholdAttr: stop},
		}},
		{"stop is exclusive: free equal to stop is not held", warn, stop, []reading{
			{free: 20, state: lowSpaceWarn, level: warnL, freeAttr: 20, thresholdAttr: warn},
		}},
		{"held resumes at exactly twice stop, and not one byte before", warn, stop, []reading{
			{free: 0, state: lowSpaceHeld, level: warnL, freeAttr: 0, thresholdAttr: stop},
			{free: 39, state: lowSpaceHeld},
			{free: 20, state: lowSpaceHeld},
			{free: 40, state: lowSpaceWarn, level: infoL, freeAttr: 40, thresholdAttr: 2 * stop},
		}},
		{"held to ok when room is back above warn", warn, stop, []reading{
			{free: 5, state: lowSpaceHeld, level: warnL, freeAttr: 5, thresholdAttr: stop},
			{free: 500, state: lowSpaceOK, level: infoL, freeAttr: 500, thresholdAttr: 2 * stop},
		}},
		{"held then warned then ok", warn, stop, []reading{
			{free: 5, state: lowSpaceHeld, level: warnL, freeAttr: 5, thresholdAttr: stop},
			{free: 60, state: lowSpaceWarn, level: infoL, freeAttr: 60, thresholdAttr: 2 * stop},
			{free: 100, state: lowSpaceOK, level: infoL, freeAttr: 100, thresholdAttr: warn},
		}},
		{"a warned disk dipping below stop and recovering is held again", warn, stop, []reading{
			{free: 30, state: lowSpaceWarn, level: warnL, freeAttr: 30, thresholdAttr: warn},
			{free: 10, state: lowSpaceHeld, level: warnL, freeAttr: 10, thresholdAttr: stop},
			{free: 39, state: lowSpaceHeld},
			{free: 41, state: lowSpaceWarn, level: infoL, freeAttr: 41, thresholdAttr: 2 * stop},
			{free: 10, state: lowSpaceHeld, level: warnL, freeAttr: 10, thresholdAttr: stop},
		}},
		{"a failed reading changes nothing when ok, and says protection is off", warn, stop, []reading{
			{fails: true, state: lowSpaceOK, level: warnL, msgHas: "protection is off"},
		}},
		{"a failed reading changes nothing when warned, and says protection is off", warn, stop, []reading{
			{free: 50, state: lowSpaceWarn, level: warnL, freeAttr: 50, thresholdAttr: warn},
			{fails: true, state: lowSpaceWarn, level: warnL, msgHas: "protection is off"},
		}},
		{"a failed reading logs when only warn is on", warn, 0, []reading{
			{fails: true, state: lowSpaceOK, level: warnL, msgHas: "protection is off"},
		}},
		{"a failed reading logs when only stop is on", 0, stop, []reading{
			{fails: true, state: lowSpaceOK, level: warnL, msgHas: "protection is off"},
		}},
		{"a failed reading keeps a hold and says so once", warn, stop, []reading{
			{free: 5, state: lowSpaceHeld, level: warnL, freeAttr: 5, thresholdAttr: stop},
			{fails: true, state: lowSpaceHeld, level: warnL, msgHas: "stays held"},
			{fails: true, state: lowSpaceHeld},
			{fails: true, state: lowSpaceHeld},
			{free: 50, state: lowSpaceWarn, level: infoL, freeAttr: 50, thresholdAttr: 2 * stop},
		}},
		{"several failed readings in a row log once", warn, stop, []reading{
			{fails: true, state: lowSpaceOK, level: warnL, msgHas: "protection is off"},
			{fails: true, state: lowSpaceOK},
			{fails: true, state: lowSpaceOK},
		}},
		{"failure, success, failure logs twice", warn, stop, []reading{
			{fails: true, state: lowSpaceOK, level: warnL, msgHas: "protection is off"},
			{free: 1000, state: lowSpaceOK},
			{fails: true, state: lowSpaceOK, level: warnL, msgHas: "protection is off"},
		}},
		{"a success that changes no state still ends the streak", warn, stop, []reading{
			{free: 50, state: lowSpaceWarn, level: warnL, freeAttr: 50, thresholdAttr: warn},
			{fails: true, state: lowSpaceWarn, level: warnL},
			{free: 60, state: lowSpaceWarn},
			{fails: true, state: lowSpaceWarn, level: warnL},
		}},
		{"a failure before a hold and one during it each log", warn, stop, []reading{
			{fails: true, state: lowSpaceOK, level: warnL, msgHas: "protection is off"},
			{free: 5, state: lowSpaceHeld, level: warnL, freeAttr: 5, thresholdAttr: stop},
			{fails: true, state: lowSpaceHeld, level: warnL, msgHas: "stays held"},
		}},
		{"each hold says it once", warn, stop, []reading{
			{free: 5, state: lowSpaceHeld, level: warnL, freeAttr: 5, thresholdAttr: stop},
			{fails: true, state: lowSpaceHeld, level: warnL, msgHas: "stays held"},
			{free: 500, state: lowSpaceOK, level: infoL, freeAttr: 500, thresholdAttr: 2 * stop},
			{free: 5, state: lowSpaceHeld, level: warnL, freeAttr: 5, thresholdAttr: stop},
			{fails: true, state: lowSpaceHeld, level: warnL, msgHas: "stays held"},
		}},
		{"warn off: only the hold", 0, stop, []reading{
			{free: 30, state: lowSpaceOK},
			{free: 19, state: lowSpaceHeld, level: warnL, freeAttr: 19, thresholdAttr: stop},
			{free: 40, state: lowSpaceOK, level: infoL, freeAttr: 40, thresholdAttr: 2 * stop},
		}},
		{"stop off: only the warning", warn, 0, []reading{
			{free: 0, state: lowSpaceWarn, level: warnL, freeAttr: 0, thresholdAttr: warn},
			{free: 100, state: lowSpaceOK, level: infoL, freeAttr: 100, thresholdAttr: warn},
		}},
		{"both off: nothing ever", 0, 0, []reading{
			{free: 0, state: lowSpaceOK}, {fails: true, state: lowSpaceOK}, {fails: true, state: lowSpaceOK},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := captureLogs(t)
			h := newLowSpaceHold(tc.warn, tc.stop)
			for i, s := range tc.steps {
				var err error
				if s.fails {
					err = errNoSpace
				}
				h.Observe(s.free, 0, err)

				if got := h.Report().State; got != s.state {
					t.Fatalf("step %d (free %d, fails %v): state = %s, want %s", i, s.free, s.fails, got, s.state)
				}
				if got := h.Held(); got != (s.state == lowSpaceHeld) {
					t.Fatalf("step %d: Held() = %v in state %s", i, got, s.state)
				}
				if got := int(gaugeValue(t, metrics.DataDirLowSpaceState)); got != int(s.state) {
					t.Fatalf("step %d: state gauge = %d, want %d", i, got, s.state)
				}
				logs := rec.take()
				if s.level == noLog {
					if len(logs) != 0 {
						t.Fatalf("step %d: logged %+v, want nothing", i, logs)
					}
					continue
				}
				if len(logs) != 1 || logs[0].level != s.level.slog() {
					t.Fatalf("step %d: logged %+v, want one line at %s", i, logs, s.level.slog())
				}
				if s.fails {
					if logs[0].attrs["err"] == nil {
						t.Errorf("step %d: the failure line lacks the error: %+v", i, logs[0])
					}
					if !strings.Contains(logs[0].msg, s.msgHas) {
						t.Errorf("step %d: the failure line says %q, want it to contain %q", i, logs[0].msg, s.msgHas)
					}
					continue
				}
				if logs[0].attrs["free_bytes"] != uint64(s.freeAttr) || logs[0].attrs["threshold_bytes"] != uint64(s.thresholdAttr) {
					t.Errorf("step %d: line carries free_bytes %v threshold_bytes %v, want %d and %d",
						i, logs[0].attrs["free_bytes"], logs[0].attrs["threshold_bytes"], s.freeAttr, s.thresholdAttr)
				}
			}
		})
	}
}

// Report carries what the admin API and the channel status show: the levels,
// the resume point (0 when stop is off), the last free space and when the
// state began (zero while ok).
func TestLowSpaceHoldReport(t *testing.T) {
	captureLogs(t)
	h := newLowSpaceHold(100, 20)
	if r := h.Report(); r.State != lowSpaceOK || !r.Since.IsZero() || r.WarnBytes != 100 || r.StopBytes != 20 || r.ResumeAtBytes != 40 {
		t.Errorf("fresh report = %+v", r)
	}
	h.Observe(7, 0, nil)
	r := h.Report()
	if r.State != lowSpaceHeld || r.Since.IsZero() || r.Free != 7 {
		t.Errorf("held report = %+v", r)
	}
	since := r.Since
	h.Observe(9, 0, nil)
	h.Observe(0, 0, errNoSpace)
	if r := h.Report(); r.Since != since || r.Free != 9 {
		t.Errorf("a reading that changes no state moved the report: %+v, want since %v free 9", r, since)
	}
	h.Observe(500, 0, nil)
	if r := h.Report(); r.State != lowSpaceOK || !r.Since.IsZero() {
		t.Errorf("recovered report = %+v", r)
	}

	off := newLowSpaceHold(0, 0)
	if r := off.Report(); r.WarnBytes != 0 || r.StopBytes != 0 || r.ResumeAtBytes != 0 {
		t.Errorf("report with both levels off = %+v, want all zero", r)
	}
	huge := newLowSpaceHold(^uint64(0), ^uint64(0)-1)
	if r := huge.Report(); r.ResumeAtBytes != ^uint64(0) {
		t.Errorf("resume point with a huge stop = %d, want it capped", r.ResumeAtBytes)
	}
}

// The gauges carry the levels, and the state follows the readings.
func TestLowSpaceHoldMetrics(t *testing.T) {
	captureLogs(t)
	h := newLowSpaceHold(300, 70)
	for level, want := range map[string]float64{"warn": 300, "stop": 70} {
		if got := gaugeValue(t, metrics.DataDirLowSpaceThresholdBytes.WithLabelValues(level)); got != want {
			t.Errorf("threshold %s = %v, want %v", level, got, want)
		}
	}
	for _, step := range []struct {
		free uint64
		want float64
	}{{1000, 0}, {200, 1}, {10, 2}, {140, 1}, {300, 0}} {
		h.Observe(step.free, 0, nil)
		if got := gaugeValue(t, metrics.DataDirLowSpaceState); got != step.want {
			t.Errorf("after free %d: state gauge = %v, want %v", step.free, got, step.want)
		}
	}
	if strings.TrimSpace(lowSpaceHeld.String()) != "held" {
		t.Error("state names changed")
	}
}

// A filesystem smaller than twice stop could never end a hold, so the first
// reading that knows the total says so, once. Stop is 20, so the resume level
// is 40; a total of 0 is unknown.
func TestLowSpaceHoldWarnsOnceWhenTheFilesystemIsTooSmall(t *testing.T) {
	type step struct {
		free, total uint64
		fails       bool
		warns       bool
	}
	cases := []struct {
		name  string
		stop  uint64
		steps []step
	}{
		{"total below twice stop warns once", 20, []step{
			{free: 30, total: 39, warns: true}, {free: 30, total: 39}, {free: 30, total: 39},
		}},
		{"total of exactly twice stop is silent", 20, []step{{free: 30, total: 40}, {free: 30, total: 40}}},
		{"a larger total is silent", 20, []step{{free: 30, total: 1000}}},
		{"stop off is silent", 0, []step{{free: 3, total: 10}, {free: 3, total: 10}}},
		{"unknown total, then known, warns once", 20, []step{
			{fails: true}, {free: 30, total: 0}, {free: 30, total: 39, warns: true}, {free: 30, total: 39},
		}},
		{"a failed reading after the warning does not repeat it", 20, []step{
			{free: 30, total: 39, warns: true}, {fails: true}, {free: 30, total: 39},
		}},
		{"a total that grows after a first large one stays silent", 20, []step{
			{free: 30, total: 1000}, {free: 30, total: 39},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := captureLogs(t)
			h := newLowSpaceHold(0, tc.stop)
			for i, s := range tc.steps {
				var err error
				if s.fails {
					err = errNoSpace
				}
				before := h.Report()
				h.Observe(s.free, s.total, err)
				var small []recordedLog
				for _, l := range rec.take() {
					if l.level == slog.LevelWarn && strings.Contains(l.msg, "store.low_space.stop") {
						small = append(small, l)
					}
				}
				if s.warns != (len(small) == 1) || len(small) > 1 {
					t.Fatalf("step %d: %d small-filesystem warnings, want warns=%v", i, len(small), s.warns)
				}
				if s.warns {
					a := small[0].attrs
					if a["total_bytes"] != s.total || a["threshold_bytes"] != tc.stop || a["resume_at_bytes"] != 2*tc.stop {
						t.Errorf("step %d: attrs %v", i, a)
					}
					if !strings.Contains(small[0].msg, "could not end by itself") {
						t.Errorf("step %d: message %q", i, small[0].msg)
					}
				}
				if after := h.Report(); after.State != before.State && !s.fails && s.free >= tc.stop {
					t.Errorf("step %d: the warning moved the state to %s", i, after.State)
				}
			}
		})
	}
}
