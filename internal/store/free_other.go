//go:build !unix

package store

import "errors"

// ErrFreeBytesUnsupported: this platform has no implementation of FreeBytes.
var ErrFreeBytesUnsupported = errors.New("free disk space is not available on this platform")

// FreeBytes is not implemented off unix; callers treat the error as "unknown".
func FreeBytes(string) (uint64, error) { return 0, ErrFreeBytesUnsupported }

// Space is not implemented off unix; callers treat the error as "unknown".
func Space(string) (free, total uint64, err error) { return 0, 0, ErrFreeBytesUnsupported }
