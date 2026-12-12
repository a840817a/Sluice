package channel

// Taking an operator's channel settings in: defaults, gateway-owned fields,
// and the checks a request must pass before anything is stored.

import (
	"fmt"

	"github.com/a840817a/sluice/internal/errkind"
)

// withDefaults fills in what an operator may leave out: a DASH source, the
// passthrough key mode, and both DRM systems off. History stays as it is:
// empty means the gateway's default.
func (c Config) withDefaults() Config {
	if c.SourceType == "" {
		c.SourceType = SourceDASH
	}
	if c.KeyMode == "" {
		c.KeyMode = KeyModePassthrough
	}
	c.fillDRMSwitches(defaultDRMSwitch)
	return c
}

// intakeCreate turns a create request into the config a new channel is stored
// with. The gateway owns IsVOD, and Enabled, which holds the operator's intent
// that the channel run: a new channel is enabled and live, whatever the
// request says. Only StopChannel clears Enabled, and an edit of a running
// channel or Restart sets it; an edit of a stopped channel leaves it alone
// (updateStopped).
func intakeCreate(req Config) (Config, error) {
	cfg := req.withDefaults()
	cfg.Enabled = true
	cfg.IsVOD = false
	if err := validateCreate(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// intakeEdit checks an edit request against the stored config and returns the
// request for Store.Update's merge (mergedOperatorConfig), which keeps the
// stored key mode, content keys and IsVOD. An edit never carries content
// keys: whatever it sends is ignored.
func intakeEdit(req, stored Config) (Config, error) {
	// The raw request: a key mode left out is no request to change it. The
	// stored one is compared with its default filled in, so a channel stored
	// with none still takes an edit that names passthrough.
	if req.KeyMode != "" && req.KeyMode != stored.withDefaults().KeyMode {
		return Config{}, ErrKeyModeImmutable
	}
	req.ContentKeys = nil
	if err := validateOperatorFields(req); err != nil {
		return Config{}, err
	}
	// What would be stored must still be consistent: a source_type edit can
	// strand content keys on a channel that no longer takes them.
	next := mergedOperatorConfig(req.withDefaults(), stored, false)
	if err := next.validateContentKeys(); err != nil {
		return Config{}, errkind.Field(errkind.Invalid, "strands_keys", "source_type", 0,
			fmt.Sprintf("invalid channel configuration: key_mode and content_keys are fixed when the channel is created, "+
				"so to change the source type of a channel in decrypt mode, delete the channel and create it again (%v)", err))
	}
	return req.withDefaults(), nil
}
