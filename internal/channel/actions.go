package channel

// Action is an operation an operator may ask of a channel in its current
// state. The names are the ones the status API reports.
type Action string

const (
	// ActionRestart stops and starts the channel; on a stopped channel it
	// starts it.
	ActionRestart Action = "restart"
	// ActionStop takes a running channel offline and keeps its settings and
	// data; ActionRestart starts it again.
	ActionStop Action = "stop"
	// ActionTransitionToVOD starts the VOD transition by hand, or retries a
	// failed one.
	ActionTransitionToVOD Action = "transition_to_vod"
	// ActionRestoreToLive brings a VOD channel back to live ingest.
	ActionRestoreToLive Action = "restore_to_live"
	// ActionExport packages a VOD channel's stored segments into one file.
	ActionExport Action = "export"
	// ActionAddKeys adds content keys to a DASH channel that decrypts.
	ActionAddKeys Action = "add_keys"
)

// allowedActions lists what the manager would accept for a channel right
// now, so a client never has to work it out from the mode. cfg is the stored
// configuration, rt the running channel or nil, and busy whether an Export of
// the channel is queued or running, which refuses anything that restarts it.
//
// Each rule is the check of the operation it names: Restart, TransitionToVOD
// (modeTransitions), RestoreToLive, StopChannel, Preflight/StartExport, AddContentKeys.
func allowedActions(cfg Config, rt *channelRuntime, busy bool) []Action {
	actions := []Action{}
	if !busy {
		actions = append(actions, ActionRestart)
	}
	if rt != nil && rt.Mode() != ModeTransitioning && !busy {
		actions = append(actions, ActionStop)
	}
	if rt != nil && allowedFrom(modeTransitions[transitionClaimManual].from, rt.Mode()) {
		actions = append(actions, ActionTransitionToVOD)
	}
	if cfg.IsVOD && !busy {
		actions = append(actions, ActionRestoreToLive)
	}
	if rt != nil && rt.Mode() == ModeVOD && rt.VODIndex() != nil {
		actions = append(actions, ActionExport)
	}
	if cfg.IsDASHDecrypt() {
		actions = append(actions, ActionAddKeys)
	}
	return actions
}
