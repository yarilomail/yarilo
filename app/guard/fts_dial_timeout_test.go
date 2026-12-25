package guard_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Every session-side FTS pool dials within fts_dial_timeout, not within a time
// written in the code (#3020).
func TestFTSPoolsDialWithTheConfiguredTimeout(t *testing.T) {
	call := regexp.MustCompile(`ftsproto\.NewPool\([^\n]*\)`)
	n := 0
	for _, path := range goFiles(t, "../..") {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range call.FindAllString(string(b), -1) {
			n++
			if !strings.HasSuffix(c, ".DialTimeout())") {
				t.Errorf("%s: %s does not pass FTSConfig.DialTimeout()", path, c)
			}
		}
	}
	if n < 2 {
		t.Fatalf("found %d FTS pools, want at least 2", n)
	}
}
