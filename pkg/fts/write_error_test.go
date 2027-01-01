package fts

import (
	"errors"
	"fmt"
	"testing"
)

// A marked error keeps its text and its cause, is found through a wrap, and
// no error stays none.
func TestAsWriteError(t *testing.T) {
	cause := errors.New("no space left on device")
	for _, tc := range []struct {
		name  string
		err   error
		write bool
	}{
		{"marked", AsWriteError(cause), true},
		{"marked and wrapped", fmt.Errorf("build: %w", AsWriteError(cause)), true},
		{"not marked", cause, false},
	} {
		var w *WriteError
		if got := errors.As(tc.err, &w); got != tc.write || !errors.Is(tc.err, cause) {
			t.Errorf("%s: write error %v, cause kept %v", tc.name, got, errors.Is(tc.err, cause))
		}
	}
	if err := AsWriteError(nil); err != nil {
		t.Errorf("nil became %v", err)
	}
	if got := AsWriteError(cause).Error(); got != cause.Error() {
		t.Errorf("text %q, want %q", got, cause)
	}
}
