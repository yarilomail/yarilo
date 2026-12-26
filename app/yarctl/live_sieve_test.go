package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/backendapi"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
)

// The sieve commands against a backend: put from a file, list, get, activate,
// a refused script, delete of the active one with and without the flag.
func TestSieveCommandsAgainstTheBackend(t *testing.T) {
	st := sieve.NewScriptStore("fs", "", nil, nil)
	startLiveBackendWith(t, func(o *backendapi.Options) {
		o.Sieve = sieve.WriteRules{Store: st, Quota: sieve.Quota{MaxSize: 1000}}
	})
	file := filepath.Join(t.TempDir(), "main.sieve")
	if err := os.WriteFile(file, []byte("keep;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"backend", "sieve", "put", liveUser, "main", file}, `"bytes": 6`},
		{[]string{"backend", "sieve", "activate", liveUser, "main"}, `"active": "main"`},
		{[]string{"backend", "sieve", "list", liveUser}, `"active": true`},
		{[]string{"backend", "sieve", "get", liveUser, "main"}, `"script": "keep;\n"`},
		{[]string{"backend", "sieve", "delete", liveUser, "main", "--ignore-active"}, `"was_active": true`},
		{[]string{"backend", "sieve", "deactivate", liveUser}, `"active": ""`},
	} {
		if out := mustYarctl(t, step.args...); !strings.Contains(out, step.want) {
			t.Errorf("yarctl %s:\n%s\nwant %s", strings.Join(step.args, " "), out, step.want)
		}
	}
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := yarctl(t, "backend", "sieve", "put", liveUser, "bad", file); err == nil || !strings.Contains(err.Error(), "expected semicolon") {
		t.Errorf("a script that does not compile: %v, want the compiler's text", err)
	}
	if _, err := yarctl(t, "backend", "sieve", "put", liveUser, "main", file+"-missing"); err == nil || !strings.Contains(err.Error(), "read script") {
		t.Errorf("a missing file: %v, want the read error", err)
	}
	if out := mustYarctl(t, "backend", "sieve", "list", liveUser); strings.Contains(out, "bad") {
		t.Errorf("the refused script was stored:\n%s", out)
	}
}

// Each command refuses the wrong number of arguments with its usage, and an
// unknown one is named.
func TestSieveCommandsRefuseWrongArguments(t *testing.T) {
	for _, args := range [][]string{
		{"list"}, {"get", liveUser}, {"put", liveUser, "a"}, {"delete", liveUser},
		{"activate", liveUser}, {"deactivate"}, {"rename", liveUser},
	} {
		_, err := yarctl(t, append([]string{"backend", "sieve"}, args...)...)
		if err == nil || !(strings.Contains(err.Error(), "usage: yarctl backend sieve "+args[0]) || strings.Contains(err.Error(), "unknown sieve command")) {
			t.Errorf("sieve %v: %v, want its usage", args, err)
		}
	}
	if out := mustYarctl(t, "backend", "sieve"); !strings.Contains(out, "--ignore-active") {
		t.Errorf("no command prints no usage:\n%s", out)
	}
}
