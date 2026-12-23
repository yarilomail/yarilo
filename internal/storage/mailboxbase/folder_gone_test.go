package mailboxbase

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Only a deleted folder, however wrapped, is the self-healed case: it is
// counted for its site and logged at Debug; any other error is the caller's
// to warn about, and nothing is counted or logged for it.
func TestFolderGoneTakesOnlyADeletedFolder(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	for _, tc := range []struct {
		name string
		err  error
		gone bool
	}{
		{"wrapped twice", fmt.Errorf("op: %w", fmt.Errorf("maildir: align uid space: %w", mailbox.ErrFolderGone)), true},
		{"bare", mailbox.ErrFolderGone, true},
		{"another error", errors.New("mailbox: folder was deleted"), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			before := testutil.ToFloat64(metricFolderGone.WithLabelValues(FolderGoneReconcile))
			if got := FolderGone(FolderGoneReconcile, "u@d", "Junk", tc.err); got != tc.gone {
				t.Fatalf("FolderGone = %v, want %v", got, tc.gone)
			}
			want := 0.0
			if tc.gone {
				want = 1
			}
			if d := testutil.ToFloat64(metricFolderGone.WithLabelValues(FolderGoneReconcile)) - before; d != want {
				t.Errorf("counted %v, want %v", d, want)
			}
			logged := buf.String()
			if tc.gone != strings.Contains(logged, "level=DEBUG") || strings.Contains(logged, "level=WARN") {
				t.Errorf("logged %q", logged)
			}
		})
	}
}
