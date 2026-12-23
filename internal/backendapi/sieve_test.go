package backendapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const sieveUser = "alice@example.com"

// sieveServer serves the sieve routes for one userdb user whose home is not
// the resolver's template, with the store ManageSieve sessions open.
func sieveServer(t *testing.T) (*httptest.Server, *sieve.IndexedStore, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "userdb-home")
	udb := &stubIteratorUserdb{users: map[string]*protocol.UserInfo{
		sieveUser: {Username: sieveUser, UID: 1001, GID: 1001, Home: home, MailLocation: "maildir:~/Maildir"},
	}}
	locker := lockstest.Server(t)()
	st := sieve.NewScriptStore("fs", "", locker, nil)
	s := New(Options{
		Resolver:   &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		Locker:     locker,
		AuthClient: spawnAuthMaster(t, udb),
		Sieve: sieve.WriteRules{
			Store:      st,
			Quota:      sieve.Quota{MaxSize: 200, MaxScripts: 3},
			Extensions: sieve.ExtensionSet{Deny: []string{"vacation"}},
		},
	})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, st, home
}

func sievePost(t *testing.T, ts *httptest.Server, verb string, body map[string]any) (int, map[string]any) {
	t.Helper()
	code, raw := doJSON(t, ts, http.MethodPost, "/api/backend/sieve/"+verb, "", body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v (%s)", verb, err, raw)
	}
	return code, out
}

// Put, list, get, activate, delete through the routes land in the userdb
// home the store keeps for ManageSieve, and each answer says what it did.
func TestSieveRoutesManageTheUsersScripts(t *testing.T) {
	ts, st, home := sieveServer(t)
	ctx := context.Background()
	steps := []struct {
		verb string
		body map[string]any
		code int
		want string
	}{
		{"put", map[string]any{"name": "a", "script": "keep;\n"}, 200, `"bytes":6`},
		{"put", map[string]any{"name": "b", "script": "discard;\n"}, 200, `"active":false`},
		{"activate", map[string]any{"name": "a"}, 200, `"active":"a"`},
		{"list", map[string]any{}, 200, `"scripts":[{"name":"a","active":true},{"name":"b","active":false}]`},
		{"get", map[string]any{"name": "b"}, 200, `"script":"discard;\n"`},
		{"get", map[string]any{"name": "nope"}, 404, "does not exist"},
		{"put", map[string]any{"name": "a", "script": "stop;\n"}, 200, `"active":true`},
		{"delete", map[string]any{"name": "a"}, 409, "active"},
		{"delete", map[string]any{"name": "b"}, 200, `"was_active":false`},
		{"activate", map[string]any{"name": "gone"}, 404, "does not exist"},
		{"activate", map[string]any{"name": sieve.FallbackDefaultName}, 404, "does not exist"},
		{"delete", map[string]any{"name": "a", "ignore_active": true}, 200, `"was_active":true`},
		{"list", map[string]any{}, 200, `"active":"","scripts":[]`},
		{"activate", map[string]any{"name": ""}, 200, `"active":""`},
		{"get", map[string]any{"name": "a/b"}, 400, "invalid script name"},
	}
	for i, step := range steps {
		step.body["user"] = sieveUser
		code, raw := doJSON(t, ts, http.MethodPost, "/api/backend/sieve/"+step.verb, "", step.body)
		if code != step.code || !strings.Contains(string(raw), step.want) {
			t.Fatalf("step %d %s %v: HTTP %d %s, want %d and %s", i, step.verb, step.body, code, raw, step.code, step.want)
		}
	}
	if src, found, _ := st.GetScript(ctx, sieveUser, home, "a"); found {
		t.Errorf("a still stored in the userdb home: %q", src)
	}
}

// A script the PUTSCRIPT checks refuse is answered 422 with the step and the
// check's text, and nothing is written; a user the userdb does not know is
// 404 and a missing store 503.
func TestSievePutRefusesWhatPutScriptRefuses(t *testing.T) {
	ts, st, home := sieveServer(t)
	for _, tc := range []struct {
		name, script, step, text string
	}{
		{"x", "keep", "compile", ""},
		{"x", "require \"vacation\";\nvacation \"x\";\n", "forbidden", "vacation"},
		{"x", "redirect \"a@example.com\";\n", "redirect", "redirect"},
		{"x", strings.Repeat("#", 201), "quota", "too large"},
		{sieve.FallbackDefaultName, "keep;\n", "reserved", "reserved"},
	} {
		code, out := sievePost(t, ts, "put", map[string]any{"user": sieveUser, "name": tc.name, "script": tc.script})
		if code != http.StatusUnprocessableEntity || out["step"] != tc.step || !strings.Contains(out["error"].(string), tc.text) {
			t.Errorf("%s: HTTP %d %v, want 422 step %s saying %q", tc.step, code, out, tc.step, tc.text)
		}
	}
	if names, _ := st.ListScripts(context.Background(), sieveUser, home); len(names) != 0 {
		t.Errorf("refused scripts were written: %v", names)
	}
	if code, _ := sievePost(t, ts, "list", map[string]any{"user": "bob@example.com"}); code != http.StatusNotFound {
		t.Errorf("unknown user: HTTP %d, want 404", code)
	}
	bare := httptest.NewServer(New(Options{}).Handler())
	t.Cleanup(bare.Close)
	if code, _ := sievePost(t, bare, "list", map[string]any{"user": sieveUser}); code != http.StatusServiceUnavailable {
		t.Errorf("no store: HTTP %d, want 503", code)
	}
}

// Deliveries read the active script while the route replaces it: each one
// gets the old text or the new one whole, under the same name, so the
// replaced script stays active and nothing in between is ever run.
func TestReplacingTheActiveScriptDuringDelivery(t *testing.T) {
	ts, st, home := sieveServer(t)
	ctx := context.Background()
	versions := []string{"keep;\n", "discard;\n", "stop;\n"}
	if code, out := sievePost(t, ts, "put", map[string]any{"user": sieveUser, "name": "main", "script": versions[0]}); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	if code, out := sievePost(t, ts, "activate", map[string]any{"user": sieveUser, "name": "main"}); code != 200 {
		t.Fatalf("activate: %d %v", code, out)
	}
	var done atomic.Bool
	var reads atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for range 4 {
		wg.Go(func() {
			for !done.Load() {
				src, name, err := st.LoadActiveScript(ctx, sieveUser, home)
				reads.Add(1)
				ok := false
				for _, v := range versions {
					ok = ok || string(src) == v
				}
				if err != nil || name != "main" || !ok {
					select {
					case errs <- name + ": " + string(src) + " " + errString(err):
					default:
					}
					return
				}
			}
		})
	}
	for i := range 60 {
		v := versions[(i+1)%len(versions)]
		code, out := sievePost(t, ts, "put", map[string]any{"user": sieveUser, "name": "main", "script": v})
		if code != 200 || out["active"] != true {
			t.Fatalf("replace %d: HTTP %d %v, want the script to stay active", i, code, out)
		}
	}
	done.Store(true)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Errorf("a delivery read %s", e)
	}
	if reads.Load() < 60 {
		t.Errorf("only %d delivery reads ran beside the 60 writes", reads.Load())
	}
	src, name, _ := st.LoadActiveScript(ctx, sieveUser, home)
	if name != "main" || string(src) != versions[60%len(versions)] {
		t.Errorf("after the writes the active script is %q %q, want main with the last text", name, src)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// brokenScripts is a store whose reads and writes all fail.
type brokenScripts struct{ sieve.ScriptStore }

var errBroken = errorString("store down")

type errorString string

func (e errorString) Error() string { return string(e) }

func (brokenScripts) ListScripts(context.Context, string, string) ([]string, error) {
	return nil, errBroken
}
func (brokenScripts) ActiveScriptName(context.Context, string, string) (string, error) {
	return "", errBroken
}
func (brokenScripts) GetScript(context.Context, string, string, string) ([]byte, bool, error) {
	return nil, false, errBroken
}
func (brokenScripts) Deactivate(context.Context, string, string) error { return errBroken }
func (brokenScripts) DefaultScriptName() string                        { return sieve.FallbackDefaultName }

// A store that fails is the server's error on every route, never a refused
// script or a missing one; a request without a user or with a bad name is 400.
func TestSieveRoutesAnswerAStoreFailure(t *testing.T) {
	ts, _, _ := sieveServer(t)
	s := New(Options{
		Resolver: &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
		Sieve:    sieve.WriteRules{Store: brokenScripts{}, Quota: sieve.Quota{MaxScripts: 1}},
	})
	broken := httptest.NewServer(s.Handler())
	t.Cleanup(broken.Close)
	for _, tc := range []struct {
		verb string
		body map[string]any
	}{
		{"list", map[string]any{}},
		{"get", map[string]any{"name": "a"}},
		{"put", map[string]any{"name": "a", "script": "keep;\n"}},
		{"delete", map[string]any{"name": "a"}},
		{"activate", map[string]any{"name": "a"}},
		{"activate", map[string]any{"name": ""}},
	} {
		tc.body["user"] = sieveUser
		if code, out := sievePost(t, broken, tc.verb, tc.body); code != http.StatusInternalServerError || !strings.Contains(out["error"].(string), "store down") {
			t.Errorf("%s %v: HTTP %d %v, want 500 with the store's error", tc.verb, tc.body, code, out)
		}
	}
	for _, tc := range []struct {
		verb string
		body map[string]any
	}{
		{"list", map[string]any{"user": ""}},
		{"put", map[string]any{"user": sieveUser, "name": "", "script": "keep;\n"}},
		{"activate", map[string]any{"user": sieveUser, "name": "a/b"}},
	} {
		if code, _ := sievePost(t, ts, tc.verb, tc.body); code != http.StatusBadRequest {
			t.Errorf("%s %v: HTTP %d, want 400", tc.verb, tc.body, code)
		}
	}
}
