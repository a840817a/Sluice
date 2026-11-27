package channel

import (
	"slices"
	"testing"

	"github.com/a840817a/sluice/internal/index"
)

// The expected lists are written out per row rather than computed from the
// rules, so a change to a rule has to change a row. static_ingesting and
// vod_failed both accept a manual transition (modeTransitions); the admin card
// once hid it from them.
func TestAllowedActions(t *testing.T) {
	const (
		restart = ActionRestart
		toVOD   = ActionTransitionToVOD
		restore = ActionRestoreToLive
		export  = ActionExport
		keys    = ActionAddKeys
	)
	decrypt := Config{KeyMode: KeyModeDecrypt}
	vodCfg := Config{IsVOD: true}
	for _, tc := range []struct {
		name string
		cfg  Config
		// stopped means no runtime; otherwise mode is the running mode.
		stopped bool
		mode    ChannelMode
		noIndex bool // a VOD runtime whose index is not built yet
		busy    bool
		want    []Action
	}{
		{"stopped", Config{}, true, 0, false, false, []Action{restart}},
		{"stopped, export active", Config{}, true, 0, false, true, []Action{}},
		{"stopped VOD channel", vodCfg, true, 0, false, false, []Action{restart, restore}},
		{"stopped VOD channel, export active", vodCfg, true, 0, false, true, []Action{}},
		{"stopped DASH decrypt", decrypt, true, 0, false, false, []Action{restart, keys}},
		{"live", Config{}, false, ModeLive, false, false, []Action{restart, toVOD}},
		{"live DASH decrypt", decrypt, false, ModeLive, false, false, []Action{restart, toVOD, keys}},
		{"static_ingesting", Config{}, false, ModeStaticIngesting, false, false, []Action{restart, toVOD}},
		{"transitioning", Config{}, false, ModeTransitioning, false, false, []Action{restart}},
		{"vod_failed", Config{}, false, ModeVODFailed, false, false, []Action{restart, toVOD}},
		{"vod", vodCfg, false, ModeVOD, false, false, []Action{restart, restore, export}},
		{"vod, export active", vodCfg, false, ModeVOD, false, true, []Action{export}},
		{"vod DASH decrypt", Config{IsVOD: true, KeyMode: KeyModeDecrypt}, false, ModeVOD, false, false, []Action{restart, restore, export, keys}},
		{"vod without its index", vodCfg, false, ModeVOD, true, false, []Action{restart, restore}},
		{"HLS decrypt takes no keys", Config{SourceType: SourceHLS, KeyMode: KeyModeDecrypt}, false, ModeLive, false, false, []Action{restart, toVOD}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rt *channelRuntime
			if !tc.stopped {
				rt = newRuntime("ch", tc.cfg, &ingestPipeline{index: index.NewChannelIndex(index.PublishAVBarrier, index.Retention{})})
				driveMode(t, rt, tc.mode)
				if tc.mode == ModeVOD && !tc.noIndex {
					rt.vodIndex.Store(index.NewChannelIndex(index.PublishAVBarrier, index.Retention{}))
				}
			}
			got := allowedActions(tc.cfg, rt, tc.busy)
			if !slices.Equal(got, tc.want) {
				t.Errorf("allowedActions = %v, want %v", got, tc.want)
			}
		})
	}
}
