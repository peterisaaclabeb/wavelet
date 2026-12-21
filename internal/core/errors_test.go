package core

import (
	"errors"
	"fmt"
	"testing"
)

func TestMark(t *testing.T) {
	cause := errors.New("disk full")
	err := fmt.Errorf("saving: %w", Mark(fmt.Errorf("writing: %w", cause), ErrNotConnected))
	if err.Error() != "saving: writing: disk full" || !errors.Is(err, ErrNotConnected) || !errors.Is(err, cause) || errors.Is(err, ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if Mark(nil, ErrNotFound) != nil {
		t.Fatal("Mark(nil) is not nil")
	}
}
