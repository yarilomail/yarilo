package guard

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// tokenArg is a credential in a command's own argument, where ps and the job
// log can see it: an Authorization header built from a variable.
var tokenArg = regexp.MustCompile(`-H\s+["']Authorization:[^"']*\$`)

// No workflow or script gives curl a token as an argument: the header is read
// from stdin (printf ... | curl -H @-), as hack/release/github.sh does.
func TestNoTokenInACurlArgument(t *testing.T) {
	var files []string
	for _, pattern := range []string{"../../.github/workflows/*.yml", "../../hack/*/*.sh", "../../hack/*.sh"} {
		found, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, found...)
	}
	if len(files) < 10 {
		t.Fatalf("found %d files, want the workflows and hack scripts", len(files))
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if tokenArg.MatchString(line) {
				t.Errorf("%s:%d passes a token as a curl argument: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}

// The pattern catches the shapes that leak and passes the one that does not.
func TestTheTokenArgumentPattern(t *testing.T) {
	for _, c := range []struct {
		line string
		want bool
	}{
		{`curl -fsS -H "Authorization: Bearer ${GH_TOKEN}" \`, true},
		{`curl -sSf -H "Authorization: Bearer $GH_TOKEN" \`, true},
		{`-H 'Authorization: token $T'`, true},
		{`printf 'Authorization: Bearer %s\n' "$GH_TOKEN" | curl -sSf -H @- \`, false},
		{`-H "Accept: ${ACCEPT}"`, false},
	} {
		if got := tokenArg.MatchString(c.line); got != c.want {
			t.Errorf("%q: %v, want %v", c.line, got, c.want)
		}
	}
}
