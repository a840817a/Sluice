// Package errkind lets an error carry its own classification, so the layer
// that reports it (the HTTP API) maps a Kind to a status once instead of
// matching every sentinel error by hand.
package errkind

import "errors"

// Kind is the class of a failure.
type Kind uint8

const (
	// Internal is an unclassified failure: the server's fault.
	Internal Kind = iota
	// Invalid: the request is malformed or asks for something not allowed.
	Invalid
	// Unauthorized: the caller is not authenticated.
	Unauthorized
	// NotFound: the thing asked for does not exist.
	NotFound
	// Conflict: the request is fine but not possible in the current state.
	Conflict
	// Unavailable: the service cannot take the request right now.
	Unavailable
)

// Error is a classified error. Code is a stable machine-readable name.
// Field is the JSON name of the request field at fault and Item the 1-based
// position in a list field; both are zero when they do not apply.
type Error struct {
	Kind  Kind
	Code  string
	Field string
	Item  int
	Msg   string
}

func (e *Error) Error() string { return e.Msg }

// New returns a classified error without a field.
func New(k Kind, code, msg string) *Error {
	return &Error{Kind: k, Code: code, Msg: msg}
}

// Field returns a classified error that names a request field, and an item
// of it when item is not zero.
func Field(k Kind, code, field string, item int, msg string) *Error {
	return &Error{Kind: k, Code: code, Field: field, Item: item, Msg: msg}
}

// As returns the first *Error in err's chain.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// KindOf is the Kind of the first *Error in err's chain, or Internal.
func KindOf(err error) Kind {
	if e, ok := As(err); ok {
		return e.Kind
	}
	return Internal
}
