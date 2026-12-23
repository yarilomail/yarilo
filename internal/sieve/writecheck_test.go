package sieve

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Each rule refuses on its own, in order, and a script that passes them all
// is allowed; the store is not written by a check.
func TestWriteRulesCheckEachStepInOrder(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	store := &FsScriptStore{DefaultName: "yarilo"}
	if err := store.SaveScript(ctx, "u", home, "old", []byte("keep;\n")); err != nil {
		t.Fatal(err)
	}
	rules := WriteRules{
		Store:        store,
		Quota:        Quota{MaxSize: 64, MaxScripts: 2},
		Extensions:   ExtensionSet{Deny: []string{"vacation"}},
		MaxRedirects: 0,
	}
	for _, tc := range []struct {
		name, script, src string
		step              CheckStep
		text              string
	}{
		{"passes", "new", "keep;\n", 0, ""},
		{"bad name", "a/b", "keep;\n", StepName, "invalid script name"},
		{"reserved", "yarilo", "keep;\n", StepReserved, "script name is reserved"},
		{"name before quota", "yarilo", strings.Repeat("#", 100), StepReserved, ""},
		{"too large", "new", strings.Repeat("#", 65), StepQuota, "too large"},
		{"quota before compile", "new", strings.Repeat("x", 65), StepQuota, ""},
		{"compile", "new", "keep", StepCompile, ""},
		{"forbidden", "new", "require \"vacation\";\nvacation \"x\";\n", StepForbidden, "vacation"},
		{"redirect", "new", "redirect \"a@example.com\";\n", StepRedirect, "redirect"},
	} {
		err := rules.Check(ctx, "u", home, tc.script, []byte(tc.src))
		var ce *CheckError
		switch {
		case tc.step == 0 && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.step == 0:
		case !errors.As(err, &ce) || ce.Step != tc.step:
			t.Errorf("%s: %v, want step %d", tc.name, err, tc.step)
		case tc.text != "" && !strings.Contains(err.Error(), tc.text):
			t.Errorf("%s: %q, want it to say %q", tc.name, err, tc.text)
		}
	}
	names, err := store.ListScripts(ctx, "u", home)
	if err != nil || len(names) != 1 {
		t.Fatalf("scripts after the checks %v (%v), want only the stored one", names, err)
	}
}

// A store that cannot answer the quota question is the server's error, not a
// refused script.
func TestWriteRulesPassTheStoresErrorThrough(t *testing.T) {
	boom := errors.New("store down")
	rules := WriteRules{Store: failingList{ScriptStore: &FsScriptStore{DefaultName: "yarilo"}, err: boom}, Quota: Quota{MaxScripts: 1}}
	err := rules.Check(context.Background(), "u", t.TempDir(), "new", []byte("keep;\n"))
	var ce *CheckError
	if !errors.Is(err, boom) || errors.As(err, &ce) {
		t.Fatalf("err %v, want the store's error and no CheckError", err)
	}
}

type failingList struct {
	ScriptStore
	err error
}

func (f failingList) ListScripts(context.Context, string, string) ([]string, error) {
	return nil, f.err
}
