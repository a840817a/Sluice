package channel

import "github.com/a840817a/sluice/internal/errkind"

// The errors a Manager operation reports. Each carries its own classification
// (see errkind), so the HTTP API maps it to a status without knowing which
// operation produced it. Callers wrap them with fmt.Errorf("%w: ...") to add
// detail; errors.Is still matches.
var (
	// ErrChannelNotFound: no channel has that ID.
	ErrChannelNotFound = errkind.New(errkind.NotFound, "channel_not_found", "channel not found")
	// ErrChannelExists: a channel already has that ID.
	ErrChannelExists = errkind.New(errkind.Conflict, "channel_exists", "channel already exists")
	// ErrInvalidChannelID: the ID does not match validChannelID.
	ErrInvalidChannelID = errkind.New(errkind.Invalid, "invalid_channel_id", "channel id must match [a-zA-Z0-9_-]{1,64}")
	// ErrKeyModeImmutable: an edit asked for a key_mode other than the one the
	// channel was created with.
	ErrKeyModeImmutable = errkind.New(errkind.Invalid, "key_mode_immutable",
		"key_mode cannot be changed after the channel is created; "+
			"to use another key_mode, delete the channel and create it again")
	// ErrInvalidConfig: an edit would leave the channel's stored settings
	// inconsistent.
	ErrInvalidConfig = errkind.New(errkind.Invalid, "invalid_config", "invalid channel configuration")
	// ErrPurgeIncomplete: the channel was deleted, but some of its data could not
	// be removed from disk.
	ErrPurgeIncomplete = errkind.New(errkind.Internal, "purge_incomplete", "channel deleted, but its data could not be fully removed")
	// ErrKeysNotApplicable: the channel is not a DASH source in decrypt mode.
	ErrKeysNotApplicable = errkind.New(errkind.Invalid, "keys_not_applicable", "content keys can only be added to a dash channel with key_mode decrypt")
	// ErrInvalidContentKeys: the request's keys are empty, malformed or repeat
	// a KID.
	ErrInvalidContentKeys = errkind.New(errkind.Invalid, "invalid_content_keys", "invalid content keys")
	// ErrContentKeyExists: the channel already stores a key for one of the KIDs.
	// Keys are only ever added, never replaced.
	ErrContentKeyExists = errkind.New(errkind.Conflict, "content_key_exists", "content key already exists")
	// ErrExportActive: an Export is queued or running for the channel, so it
	// cannot be restarted, restored to live, or edited in a way that restarts it.
	ErrExportActive = errkind.New(errkind.Conflict, "export_active", "an export is queued or running for this channel")
	// ErrChannelNotRunning: the channel is configured but has no runtime.
	ErrChannelNotRunning = errkind.New(errkind.Conflict, "channel_not_running", "channel is not running")
	// ErrWrongMode: the channel's mode does not allow the operation.
	ErrWrongMode = errkind.New(errkind.Conflict, "wrong_mode", "channel is in the wrong mode for this operation")
)
