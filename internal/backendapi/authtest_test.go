package backendapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"

	loginauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/passwdfile"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

const (
	testPassword   = "s3cret-pass"
	masterPassword = "m4ster-pass"
)

// passwordFixture is a real auth service on a passwd-file: its client
// listener for the tests and its master listener for the lookups, behind a
// backend API.
type passwordFixture struct {
	ts    *httptest.Server
	cache *protocol.Cache
	login *loginauth.Client
}

func writePasswd(t *testing.T, name, body string) *passwdfile.DB {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := passwdfile.New(passwdfile.Config{Path: p})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func newPasswordFixture(t *testing.T) *passwordFixture {
	t.Helper()
	s256, err := sasl.GenerateScramSha256Credentials(testPassword, 4096)
	if err != nil {
		t.Fatal(err)
	}
	s1, err := sasl.GenerateScramSha1Credentials(testPassword, 4096)
	if err != nil {
		t.Fatal(err)
	}
	users := writePasswd(t, "users", strings.Join([]string{
		"alice@a.test:{PLAIN}" + testPassword + "::::/home/alice::proxy=y pass=backend-secret allow_nets=10.0.0.0/8,127.0.0.1",
		"bob@a.test:{SCRAM-SHA-256}" + sasl.EncodeScramCredentials(s256) + "::::/home/bob::",
		"carol@a.test:{SCRAM-SHA-1}" + sasl.EncodeScramCredentials(s1) + "::::/home/carol::",
		"dave@b.test:{PLAIN}" + testPassword + "::::/home/dave::",
	}, "\n")+"\n")
	masters := writePasswd(t, "masters", "admin:{PLAIN}"+masterPassword+"::::::\n")
	cache := protocol.NewCache(1<<20, time.Minute, time.Minute)
	chain := []protocol.Passdb{users}

	srv := protocol.NewServer(chain, protocol.WithCache(cache), protocol.WithUserdb(users),
		protocol.WithMasterUsers(true), protocol.WithMasterdb([]protocol.Passdb{masters}))
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx, ln) //nolint:errcheck
	login, err := loginauth.Dial(ln.Addr().String(), nil, loginauth.OptionsFrom(config.Defaults().AuthClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { login.Close() }) //nolint:errcheck

	master := spawnAuthMaster(t, users, protocol.WithMasterPassdbs(chain), protocol.WithMasterCache(cache))
	s := New(Options{AuthClient: master, LoginAuth: login})
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &passwordFixture{ts: ts, cache: cache, login: login}
}

func (f *passwordFixture) post(t *testing.T, path string, body any) (int, map[string]any, string) {
	t.Helper()
	code, raw := doJSON(t, f.ts, http.MethodPost, path, "", body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return code, out, string(raw)
}

func TestAuthTestRightAndWrongPassword(t *testing.T) {
	f := newPasswordFixture(t)
	for _, mech := range []string{"PLAIN", "LOGIN", "SCRAM-SHA-256", "SCRAM-SHA-1"} {
		login := map[string]string{"PLAIN": "alice@a.test", "LOGIN": "alice@a.test", "SCRAM-SHA-256": "bob@a.test", "SCRAM-SHA-1": "carol@a.test"}[mech]
		t.Run(mech, func(t *testing.T) {
			code, out, raw := f.post(t, "/api/backend/auth/test", map[string]any{"login": login, "password": testPassword, "mechanism": mech})
			if code != http.StatusOK || out["result"] != "ok" || out["user"] != login {
				t.Fatalf("right password: %d %s", code, raw)
			}
			code, out, raw = f.post(t, "/api/backend/auth/test", map[string]any{"login": login, "password": "wrong", "mechanism": mech})
			if code != http.StatusOK || out["result"] != "failed" {
				t.Fatalf("wrong password: %d %s", code, raw)
			}
		})
	}
}

// The answer carries the passdb's fields, a secret one by name only, and no
// session token: a test opens no session.
func TestAuthTestAnswersTheFieldsWithoutSecrets(t *testing.T) {
	f := newPasswordFixture(t)
	code, _, raw := f.post(t, "/api/backend/auth/test", map[string]any{"login": "alice@a.test", "password": testPassword})
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	for _, want := range []string{`["proxy","y"]`, `["pass",""]`} {
		if !strings.Contains(raw, want) {
			t.Errorf("answer %s lacks %s", raw, want)
		}
	}
	for _, leak := range []string{"backend-secret", testPassword, "token"} {
		if strings.Contains(raw, leak) {
			t.Errorf("answer %s carries %q", raw, leak)
		}
	}
}

func TestAuthTestMasterUser(t *testing.T) {
	f := newPasswordFixture(t)
	code, out, raw := f.post(t, "/api/backend/auth/test", map[string]any{"login": "dave@b.test", "password": masterPassword, "master_user": "admin"})
	if code != http.StatusOK || out["result"] != "ok" || out["user"] != "dave@b.test" {
		t.Fatalf("master login: %d %s", code, raw)
	}
	code, out, raw = f.post(t, "/api/backend/auth/test", map[string]any{"login": "dave@b.test", "password": testPassword, "master_user": "admin"})
	if code != http.StatusOK || out["result"] != "failed" {
		t.Fatalf("master with the user's password: %d %s", code, raw)
	}
}

func TestAuthTestUnknownUserFails(t *testing.T) {
	f := newPasswordFixture(t)
	code, out, raw := f.post(t, "/api/backend/auth/test", map[string]any{"login": "nobody@a.test", "password": testPassword})
	if code != http.StatusOK || out["result"] != "failed" {
		t.Fatalf("%d %s", code, raw)
	}
}

func TestAuthTestRefusals(t *testing.T) {
	f := newPasswordFixture(t)
	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"no login", map[string]any{"password": "x"}, "login required"},
		{"token mechanism", map[string]any{"login": "a", "mechanism": "XOAUTH2"}, `XOAUTH2`},
		{"master with scram", map[string]any{"login": "a", "mechanism": "SCRAM-SHA-256", "master_user": "admin"}, "needs mechanism PLAIN"},
		{"unknown info", map[string]any{"login": "a", "info": map[string]string{"session": "x", "lip": "y"}}, "info keys lip, session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, raw := f.post(t, "/api/backend/auth/test", tc.body)
			if code != http.StatusBadRequest || !strings.Contains(raw, tc.want) {
				t.Fatalf("%d %s, want 400 with %q", code, raw, tc.want)
			}
		})
	}
}

func TestAuthTestWithoutAListener(t *testing.T) {
	ts := httptest.NewServer(New(Options{}).Handler())
	t.Cleanup(ts.Close)
	for _, p := range []string{"/api/backend/auth/test", "/api/backend/auth/login"} {
		if code, body := doJSON(t, ts, http.MethodPost, p, "", map[string]any{"login": "a"}); code != http.StatusServiceUnavailable {
			t.Errorf("%s: %d %s, want 503", p, code, body)
		}
	}
}

func TestAuthLoginAnswersTheUserdbToo(t *testing.T) {
	f := newPasswordFixture(t)
	code, out, raw := f.post(t, "/api/backend/auth/login", map[string]any{"login": "alice@a.test", "password": testPassword, "info": map[string]string{"service": "pop3"}})
	if code != http.StatusOK || out["result"] != "ok" {
		t.Fatalf("%d %s", code, raw)
	}
	ud, _ := out["userdb"].(map[string]any)
	if ud["home"] != "/home/alice" {
		t.Errorf("userdb %v, want the home", ud)
	}
	code, out, raw = f.post(t, "/api/backend/auth/login", map[string]any{"login": "alice@a.test", "password": "wrong"})
	if code != http.StatusOK || out["result"] != "failed" || out["userdb"] != nil {
		t.Fatalf("wrong password: %d %s", code, raw)
	}
}

// Each test leaves one line naming the login, the service and the address,
// and the password is in no line of the backend API or the auth service.
func TestAuthTestLogsOneLineWithoutThePassword(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	f := newPasswordFixture(t)
	for _, pw := range []string{testPassword, "wrong-" + testPassword} {
		f.post(t, "/api/backend/auth/test", map[string]any{"login": "alice@a.test", "password": pw,
			"info": map[string]string{"service": "imap", "remote_ip": "127.0.0.1"}})
	}
	mu.Lock()
	logs := buf.String()
	mu.Unlock()
	if strings.Contains(logs, testPassword) {
		t.Fatalf("a log line carries the password:\n%s", logs)
	}
	n := 0
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, `"msg":"backendapi: password test"`) {
			n++
			for _, want := range []string{`"login":"alice@a.test"`, `"service":"imap"`, `"remote_ip":"127.0.0.1"`} {
				if !strings.Contains(l, want) {
					t.Errorf("line %s lacks %s", l, want)
				}
			}
		}
	}
	if n != 2 {
		t.Errorf("%d test lines, want 2:\n%s", n, logs)
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestAuthLookupAnswersThePassdbWithoutTheHash(t *testing.T) {
	f := newPasswordFixture(t)
	code, raw := doJSON(t, f.ts, http.MethodPost, "/api/backend/auth/lookup", "", map[string]any{"logins": []string{"bob@a.test"}})
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	var out []authLookupAnswer
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 1 {
		t.Fatalf("%s: %v", raw, err)
	}
	if a := out[0]; !a.Found || a.Password != "{SCRAM-SHA-256}" {
		t.Errorf("answer %+v, want the scheme alone", a)
	}
	if strings.Contains(string(raw), "4096,") {
		t.Errorf("answer carries the verifier: %s", raw)
	}
	_, raw = doJSON(t, f.ts, http.MethodPost, "/api/backend/auth/lookup", "", map[string]any{"logins": []string{"alice@a.test"}})
	if !strings.Contains(string(raw), `"hidden":["pass"]`) || strings.Contains(string(raw), "backend-secret") {
		t.Errorf("alice: %s, want pass hidden", raw)
	}
}

func TestAuthLookupUnknownUserAndMask(t *testing.T) {
	f := newPasswordFixture(t)
	if code, raw := doJSON(t, f.ts, http.MethodPost, "/api/backend/auth/lookup", "", map[string]any{"logins": []string{"nobody@a.test"}}); code != http.StatusNotFound {
		t.Errorf("unknown: %d %s, want 404", code, raw)
	}
	code, raw := doJSON(t, f.ts, http.MethodPost, "/api/backend/auth/lookup", "", map[string]any{"logins": []string{"*@a.test"}})
	var out []authLookupAnswer
	if err := json.Unmarshal(raw, &out); code != http.StatusOK || err != nil {
		t.Fatalf("%d %s", code, raw)
	}
	got := map[string]bool{}
	for _, a := range out {
		got[a.Login] = a.Found
	}
	if len(got) != 3 || !got["alice@a.test"] || !got["bob@a.test"] || !got["carol@a.test"] {
		t.Errorf("mask answered %v, want the three a.test users", got)
	}
}

// A userdb that cannot list answers a mask with 503 naming why.
func TestAuthLookupMaskOnAUserdbThatCannotList(t *testing.T) {
	users := writePasswd(t, "users", "alice@a.test:{PLAIN}x::::::\n")
	master := spawnAuthMaster(t, staticUserdb{}, protocol.WithMasterPassdbs([]protocol.Passdb{users}))
	ts := httptest.NewServer(New(Options{AuthClient: master}).Handler())
	t.Cleanup(ts.Close)
	code, raw := doJSON(t, ts, http.MethodPost, "/api/backend/auth/lookup", "", map[string]any{"logins": []string{"*"}})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(raw), "cannot list") {
		t.Fatalf("%d %s", code, raw)
	}
}

type staticUserdb struct{}

func (staticUserdb) Lookup(string) (*protocol.UserInfo, error) { return nil, nil }

// A chain of passdbs that only verify cannot answer a lookup.
func TestAuthLookupOnAVerifyOnlyPassdb(t *testing.T) {
	master := spawnAuthMaster(t, staticUserdb{}, protocol.WithMasterPassdbs([]protocol.Passdb{verifyOnly{}}))
	ts := httptest.NewServer(New(Options{AuthClient: master}).Handler())
	t.Cleanup(ts.Close)
	code, raw := doJSON(t, ts, http.MethodPost, "/api/backend/auth/lookup", "", map[string]any{"logins": []string{"a"}})
	if code != http.StatusNotImplemented || !strings.Contains(string(raw), "not supported") {
		t.Fatalf("%d %s", code, raw)
	}
}

type verifyOnly struct{}

func (verifyOnly) Authenticate(*protocol.Request) (protocol.Result, error) {
	return protocol.ResultNext, nil
}

func TestAuthCacheStatusAndReset(t *testing.T) {
	f := newPasswordFixture(t)
	f.post(t, "/api/backend/auth/test", map[string]any{"login": "alice@a.test", "password": testPassword})
	f.post(t, "/api/backend/auth/test", map[string]any{"login": "alice@a.test", "password": testPassword})
	f.post(t, "/api/backend/auth/test", map[string]any{"login": "dave@b.test", "password": "wrong"})
	code, out, raw := f.post(t, "/api/backend/auth/cache/status", map[string]any{"reset": true})
	if host, _ := os.Hostname(); out["pod"] != host || out["entries_shared"] != false {
		t.Errorf("status names pod %v shared %v, want %q and false", out["pod"], out["entries_shared"], host)
	}
	if code != http.StatusOK || out["hits"].(float64) < 1 || out["misses"].(float64) < 1 ||
		out["pos_entries"].(float64) != 1 || out["neg_entries"].(float64) != 1 || out["max_size"].(float64) != 1<<20 {
		t.Fatalf("status: %d %s", code, raw)
	}
	_, out, raw = f.post(t, "/api/backend/auth/cache/status", nil)
	if out["hits"].(float64) != 0 || out["misses"].(float64) != 0 || out["pos_entries"].(float64) != 1 || out["hit_ratio_percent"].(float64) != 0 {
		t.Fatalf("after reset: %s, want counters zero and the entries kept", raw)
	}
}

// stubLogin answers a PLAIN test with a session token, and a SCRAM test with
// a server-final it is given, and records what it was asked to retire.
type stubLogin struct {
	consumed []string
	final    []byte
}

func (s *stubLogin) AuthenticateAs(_, authcid, _, _, _, _, _ string, _ ...loginauth.Option) (*loginauth.AuthResult, error) {
	return &loginauth.AuthResult{Username: authcid, Token: "tok-1", Fields: [][2]string{{"user", authcid}}}, nil
}

func (s *stubLogin) BeginSASL(string, string, string, string, string, []byte, []byte, ...loginauth.Option) (*loginauth.SASLExchange, *loginauth.SASLStep, error) {
	return nil, &loginauth.SASLStep{Done: true, Result: &loginauth.AuthResult{Username: "u"}, Final: s.final}, nil
}

func (s *stubLogin) Consume(token string) error {
	s.consumed = append(s.consumed, token)
	return nil
}

// A test that succeeds retires the session token the service issued: no
// session follows a test.
func TestAuthTestRetiresTheSessionToken(t *testing.T) {
	stub := &stubLogin{}
	ts := httptest.NewServer(New(Options{LoginAuth: stub}).Handler())
	t.Cleanup(ts.Close)
	code, raw := doJSON(t, ts, http.MethodPost, "/api/backend/auth/test", "", map[string]any{"login": "u", "password": "p"})
	if code != http.StatusOK || len(stub.consumed) != 1 || stub.consumed[0] != "tok-1" {
		t.Fatalf("%d %s, retired %v", code, raw, stub.consumed)
	}
	if strings.Contains(string(raw), "tok-1") {
		t.Errorf("answer carries the token: %s", raw)
	}
}

// A SCRAM server whose final signature is not the one the password gives
// is not a success.
func TestAuthTestRefusesAWrongServerSignature(t *testing.T) {
	stub := &stubLogin{final: []byte("v=d3Jvbmc=")}
	ts := httptest.NewServer(New(Options{LoginAuth: stub}).Handler())
	t.Cleanup(ts.Close)
	// The stub ends the exchange at once, so the client has no signature to
	// compare yet: give it one through a first round.
	sc := newScramClient(sha256.New, "u", "p")
	sc.first()
	if _, err := sc.final([]byte("r=" + sc.nonce + "srv,s=c2FsdA==,i=4096")); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.final(stub.final); err == nil || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("a wrong server signature: %v", err)
	}
	if _, err := sc.final([]byte("v=" + base64.StdEncoding.EncodeToString(sc.serverSignature))); err != nil {
		t.Errorf("the right server signature: %v", err)
	}
}

// olderMaster is a master listener of a release before PASS and
// CACHE-STATUS, as backend-api meets it during a rollout.
func olderMaster(t *testing.T) *authclient.Client {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close() //nolint:errcheck
				_, _ = conn.Write([]byte("VERSION\tyarilo-auth-master\t1\t0\nSPID\t1\nCUID\t1\nCOOKIE\tx\nDONE\n"))
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					f := strings.Split(sc.Text(), "\t")
					switch {
					case len(f) < 2 || f[0] == "VERSION":
					case f[0] == "PASS":
						_, _ = conn.Write([]byte("FAIL\t" + f[1] + "\treason=PASS not implemented (Phase AUTH-2)\n"))
					default:
						_, _ = conn.Write([]byte("FAIL\t" + f[1] + "\treason=unknown command \"" + f[0] + "\"\n"))
					}
				}
			}(conn)
		}
	}()
	c, err := authclient.Dial(ln.Addr().String(), nil, authclient.SettingsFrom(config.Defaults().AuthClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// Against an auth service older than backend-api the lookup and the cache
// status answer 503, a temporary state of the rollout, and say why.
func TestAuthRoutesAgainstAnOlderService(t *testing.T) {
	ts := httptest.NewServer(New(Options{AuthClient: olderMaster(t)}).Handler())
	t.Cleanup(ts.Close)
	for path, body := range map[string]any{
		"/api/backend/auth/lookup":       map[string]any{"logins": []string{"alice"}},
		"/api/backend/auth/cache/status": map[string]any{},
	} {
		code, raw := doJSON(t, ts, http.MethodPost, path, "", body)
		if code != http.StatusServiceUnavailable || !strings.Contains(string(raw), "older release") {
			t.Errorf("%s: %d %s, want 503 naming the older release", path, code, raw)
		}
	}
}

// The client listener is dialled on first use and again after a failed dial:
// backend-api starts without it, the test answers 503 meanwhile, and works
// once the listener answers.
func TestAuthTestDialsTheListenerWhenUsed(t *testing.T) {
	f := newPasswordFixture(t)
	_ = f
	var dials int
	var real *loginauth.Client
	lazy := NewLazyLoginAuth(func() (*loginauth.Client, error) {
		dials++
		if real == nil {
			return nil, errors.New("connection refused")
		}
		return real, nil
	})
	ts := httptest.NewServer(New(Options{LoginAuth: lazy}).Handler())
	t.Cleanup(ts.Close)
	if dials != 0 {
		t.Fatalf("dialled %d times before use", dials)
	}
	code, raw := doJSON(t, ts, http.MethodPost, "/api/backend/auth/test", "", map[string]any{"login": "alice@a.test", "password": testPassword})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(raw), "not reachable") {
		t.Fatalf("listener down: %d %s, want 503", code, raw)
	}
	real = f.login
	code, raw = doJSON(t, ts, http.MethodPost, "/api/backend/auth/test", "", map[string]any{"login": "alice@a.test", "password": testPassword})
	if code != http.StatusOK || !strings.Contains(string(raw), `"result":"ok"`) || dials != 2 {
		t.Fatalf("listener up: %d %s after %d dials", code, raw, dials)
	}
	doJSON(t, ts, http.MethodPost, "/api/backend/auth/test", "", map[string]any{"login": "alice@a.test", "password": testPassword})
	if dials != 2 {
		t.Errorf("dialled again with a live client: %d", dials)
	}
}
