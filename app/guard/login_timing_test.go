package guard_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Every login server takes the login section's bounds, and every preamble
// listener its read bound: a construction that leaves either out runs on zero
// and closes each connection at once (docs-internal#486).
func TestLoginServersAndPreamblesTakeTheirBounds(t *testing.T) {
	for _, tc := range []struct {
		name, opens, field string
		least              int
	}{
		{"login.New", `login\.New\(login\.Options\{`, "Timing:", 7},
		{"PreambleListener", `loginproto\.PreambleListener\{`, "ReadTimeout:", 5},
	} {
		open := regexp.MustCompile(tc.opens)
		n := 0
		for _, path := range goFiles(t, "../..") {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			src := string(b)
			for _, loc := range open.FindAllStringIndex(src, -1) {
				n++
				if !strings.Contains(literal(src[loc[1]-1:]), tc.field) {
					t.Errorf("%s: a %s without %s", path, tc.name, tc.field)
				}
			}
		}
		if n < tc.least {
			t.Errorf("found %d %s, want at least %d", n, tc.name, tc.least)
		}
	}
}

// literal is the composite literal that starts at s[0] == '{'.
func literal(s string) string {
	depth := 0
	for i, r := range s {
		switch r {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return s
}
