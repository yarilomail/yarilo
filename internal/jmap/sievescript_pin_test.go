package jmap

import (
	"context"
	"fmt"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/sieve"
)

// The refusal SieveScript/set gives on each write rule, on create and on an
// update (a rename for the name rules, a new blob for the rest): type, description and properties as clients see them.
func TestSieveScriptSetAnswersEachRule(t *testing.T) {
	cases := []struct {
		name       string
		q          sieve.Quota
		exts       []string
		noRedirect bool
		seed       []string
		script     string
		as         string
		typ        string
		desc       string
		props      string
	}{
		{name: "name", script: keepScript, as: "a/b", typ: "invalidProperties", desc: "not a valid script name", props: "[name]"},
		{name: "reserved name", script: keepScript, as: "yarilo", typ: "invalidProperties", desc: "the name is reserved", props: "[name]"},
		{name: "size", q: sieve.Quota{MaxSize: 5}, script: keepScript, typ: "tooLarge", props: "[]"},
		{name: "count", q: sieve.Quota{MaxScripts: 1}, seed: []string{"a"}, script: keepScript, typ: "overQuota", desc: "script count quota exceeded (max 1 scripts)", props: "[]"},
		{name: "storage", q: sieve.Quota{MaxStorage: 10}, seed: []string{"a", "b"}, script: keepScript, typ: "overQuota", desc: "script storage quota exceeded (max 10 bytes)", props: "[]"},
		{name: "compile", script: "if true {", typ: "invalidSieve", desc: "reading command: expected a closing brace", props: "[]"},
		{name: "extension", exts: []string{"fileinto"}, script: "require \"vacation\";\nkeep;\n", typ: "invalidSieve", desc: "extension 'vacation' is not permitted", props: "[]"},
		{name: "redirect", noRedirect: true, script: "redirect \"a@example.com\";\n", typ: "invalidSieve", desc: "local policy prohibits the use of a redirect action", props: "[]"},
	}
	for _, c := range cases {
		for _, how := range []string{"create", "update"} {
			if how == "update" && c.name == "count" {
				continue // an update keeps its slot in the count
			}
			t.Run(c.name+"/"+how, func(t *testing.T) {
				s, home, st := sieveServer(t, c.q, c.exts...)
				if c.noRedirect {
					s.opts.Sieve.MaxRedirects = 0
				}
				seed := c.seed
				if how == "update" && len(seed) == 0 {
					seed = []string{"a"}
				}
				for _, n := range seed {
					if err := st.SaveScript(context.Background(), testUser, home, n, []byte(keepScript)); err != nil {
						t.Fatal(err)
					}
				}
				blob := uploadAs(t, s, testUser, c.script)
				var e map[string]any
				if how == "create" {
					as := c.as
					if as == "" {
						as = "new"
					}
					e = entry(sieveCall(t, s, "SieveScript/set", createArgs(blob, as, "")), "notCreated", "c1")
				} else {
					id := "S1"
					patch := `"blobId":"` + blob + `"`
					if c.as != "" {
						patch = `"name":"` + c.as + `"`
					}
					e = entry(sieveCall(t, s, "SieveScript/set", `{"accountId":"`+testAccount+`","update":{"`+id+`":{`+patch+`}}}`), "notUpdated", id)
				}
				props := fmt.Sprint(e["properties"])
				if e["properties"] == nil {
					props = "[]"
				}
				desc, _ := e["description"].(string)
				if e["type"] != c.typ || desc != c.desc || props != c.props {
					t.Errorf("refusal = %v, want type %s, description %q, properties %s", e, c.typ, c.desc, c.props)
				}
			})
		}
	}
}

// SieveScript/validate reports invalidSieve with the description set gives.
func TestSieveScriptValidateAnswersEachRule(t *testing.T) {
	for _, c := range []struct {
		name, script, desc string
		exts               []string
		noRedirect         bool
	}{
		{name: "UTF-8", script: "keep; # \xff\n", desc: "a script is UTF-8 of at least one character"},
		{name: "empty", script: "", desc: "a script is UTF-8 of at least one character"},
		{name: "compile", script: "if true {", desc: "reading command: expected a closing brace"},
		{name: "extension", exts: []string{"fileinto"}, script: "require \"vacation\";\nkeep;\n", desc: "extension 'vacation' is not permitted"},
		{name: "redirect", noRedirect: true, script: "redirect \"a@example.com\";\n", desc: "local policy prohibits the use of a redirect action"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _, _ := sieveServer(t, sieve.Quota{}, c.exts...)
			if c.noRedirect {
				s.opts.Sieve.MaxRedirects = 0
			}
			out := sieveCall(t, s, "SieveScript/validate", `{"accountId":"`+testAccount+`","blobId":"`+uploadAs(t, s, testUser, c.script)+`"}`)
			e, _ := out["error"].(map[string]any)
			if e["type"] != "invalidSieve" || e["description"] != c.desc {
				t.Errorf("validate = %v, want invalidSieve %q", out["error"], c.desc)
			}
		})
	}
}

// A store failure under the quota check is forbidden, not a script refusal.
func TestSieveRefusalOfAStoreFailure(t *testing.T) {
	e := sieveRefusal(fmt.Errorf("sieve/quota: %w", context.DeadlineExceeded))
	if e == nil || e.Type != "forbidden" || e.Description != "the quota could not be checked" {
		t.Errorf("refusal = %+v, want forbidden \"the quota could not be checked\"", e)
	}
}
