package errkind

import (
	"errors"
	"fmt"
	"testing"
)

func TestAsFindsWrappedKind(t *testing.T) {
	sentinel := New(Conflict, "busy", "busy")
	wrapped := fmt.Errorf("x: %w", sentinel)
	if got := KindOf(wrapped); got != Conflict {
		t.Fatalf("KindOf(wrapped) = %v, want Conflict", got)
	}
	if e, ok := As(wrapped); !ok || e.Code != "busy" {
		t.Fatalf("As(wrapped) = %v, %v", e, ok)
	}
	if got := KindOf(errors.New("plain")); got != Internal {
		t.Fatalf("KindOf(plain) = %v, want Internal", got)
	}
	if _, ok := As(errors.New("plain")); ok {
		t.Fatal("As found a classified error in a plain one")
	}
	if !errors.Is(wrapped, sentinel) {
		t.Fatal("errors.Is no longer matches the sentinel")
	}
	f := Field(Invalid, "bad", "content_keys", 3, "m")
	if f.Field != "content_keys" || f.Item != 3 || f.Kind != Invalid {
		t.Fatalf("Field = %+v", f)
	}
}
