package guard_test

import (
	"os"
	"strings"
	"testing"
)

// Every process that waits for yarilo-locks at startup bounds that wait with
// LocksClientConfig.StartupDeadline, which reads locks_client_dial_timeout,
// not with a time written in the code (#3018).
func TestLockClientStartupUsesTheConfiguredDeadline(t *testing.T) {
	const want = "context.WithTimeout(context.Background(), lc.StartupDeadline())"
	n := 0
	for _, path := range goFiles(t, "../..") {
		if strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/pkg/locks/") {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		if !strings.Contains(src, "locks.NewClientWaiting(") {
			continue
		}
		n++
		if !strings.Contains(src, want) {
			t.Errorf("%s waits for yarilo-locks without %s", path, want)
		}
	}
	if n < 3 {
		t.Fatalf("found %d files that wait for yarilo-locks, want at least 3", n)
	}
}
