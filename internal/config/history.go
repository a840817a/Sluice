package config

import (
	"fmt"
	"time"
)

// HistoryMode says how much of a channel's past stays available.
type HistoryMode string

const (
	HistoryAll     HistoryMode = "all"     // keep everything (default)
	HistoryLimited HistoryMode = "limited" // keep everything within the limits
	HistoryWindow  HistoryMode = "window"  // keep only the live window
)

// HistoryConfig is the history setting and its optional limits. The same
// three keys sit under store in the gateway config and, per channel, in the
// channel config; ParseHistory holds every rule for both.
type HistoryConfig struct {
	// History is all, limited or window. Empty means not set: a channel
	// inheriting the gateway's block. The gateway default is all.
	History HistoryMode `yaml:"history" json:"history"`
	// MaxAge is a Go duration such as "168h"; only with History limited.
	// Empty or 0 means no age limit.
	MaxAge string `yaml:"history_max_age" json:"history_max_age"`
	// MaxBytes is a size such as "500GiB" (as in store.low_space); only with
	// History limited. Empty or 0 means no byte limit.
	MaxBytes string `yaml:"history_max_bytes" json:"history_max_bytes"`

	// MaxAgeDuration and MaxBytesValue are MaxAge and MaxBytes parsed, 0 for
	// no limit; ParseHistory sets them.
	MaxAgeDuration time.Duration `yaml:"-" json:"-"`
	MaxBytesValue  uint64        `yaml:"-" json:"-"`
}

// HistoryErrorKind says what is wrong with the key a HistoryError names.
type HistoryErrorKind int

const (
	// HistoryInvalid: the value is not one the key accepts.
	HistoryInvalid HistoryErrorKind = iota + 1
	// HistoryRequired: the key (or one of its alternatives) must be set.
	HistoryRequired
	// HistoryNotApplicable: the key is set but its mode ignores it.
	HistoryNotApplicable
)

// HistoryError is a rejected history setting. Key is the full key as the
// message names it, such as "store.history_max_age"; for HistoryRequired it
// is the mode key, whose value asks for a limit.
type HistoryError struct {
	Key  string
	Kind HistoryErrorKind
	msg  string
}

func (e *HistoryError) Error() string { return e.msg }

// ParseHistory checks h and returns it with MaxAgeDuration and MaxBytesValue
// filled in. prefix goes before each key in a message, "store." for the
// gateway config. An empty mode is valid and means not set, with both limits
// empty too.
func ParseHistory(prefix string, h HistoryConfig) (HistoryConfig, error) {
	h.MaxAgeDuration, h.MaxBytesValue = 0, 0
	modeKey, ageKey, bytesKey := prefix+"history", prefix+"history_max_age", prefix+"history_max_bytes"
	fail := func(key string, kind HistoryErrorKind, format string, a ...any) (HistoryConfig, error) {
		return h, &HistoryError{Key: key, Kind: kind, msg: fmt.Sprintf(format, a...)}
	}

	switch h.History {
	case HistoryAll, HistoryLimited, HistoryWindow, "":
	default:
		return fail(modeKey, HistoryInvalid, "%s: unknown value %q (want %q, %q or %q)",
			modeKey, h.History, HistoryAll, HistoryLimited, HistoryWindow)
	}
	if h.History != HistoryLimited {
		// A limit under another mode would be ignored, which hides a
		// mistyped mode.
		for _, l := range []struct{ key, val string }{{ageKey, h.MaxAge}, {bytesKey, h.MaxBytes}} {
			if l.val != "" {
				return fail(l.key, HistoryNotApplicable, "%s is only used with %s: limited", l.key, modeKey)
			}
		}
		return h, nil
	}

	if h.MaxAge != "" {
		d, err := time.ParseDuration(h.MaxAge)
		if err != nil {
			return fail(ageKey, HistoryInvalid, "%s: invalid duration %q (want a Go duration such as 168h, or 0)", ageKey, h.MaxAge)
		}
		if d < 0 {
			return fail(ageKey, HistoryInvalid, "%s: %q is negative", ageKey, h.MaxAge)
		}
		h.MaxAgeDuration = d
	}
	if h.MaxBytes != "" {
		n, err := parseSize(h.MaxBytes)
		if err != nil {
			return fail(bytesKey, HistoryInvalid, "%s: %v", bytesKey, err)
		}
		h.MaxBytesValue = n
	}
	if h.MaxAgeDuration == 0 && h.MaxBytesValue == 0 {
		return fail(modeKey, HistoryRequired, "%s: limited needs %s or %s", modeKey, ageKey, bytesKey)
	}
	return h, nil
}
