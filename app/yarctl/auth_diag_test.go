package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	loginauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/passwdfile"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/backendapi"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// diagAPI is a backend-api in front of a real auth service on a passwd-file,
// its client and master listeners both.
func diagAPI(t *testing.T) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "users")
	body := "alice@a.test:{PLAIN}pw1::::/home/alice::proxy=y pass=hidden-value\nbob@a.test:{SHA512-CRYPT}$6$x$y::::/home/bob::\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	users, err := passwdfile.New(passwdfile.Config{Path: p})
	if err != nil {
		t.Fatal(err)
	}
	chain := []protocol.Passdb{users}
	cache := protocol.NewCache(1<<20, time.Minute, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	serve := func(srv interface {
		Serve(context.Context, net.Listener) error
	}) string {
		ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go srv.Serve(ctx, ln) //nolint:errcheck
		return ln.Addr().String()
	}
	clientAddr := serve(protocol.NewServer(chain, protocol.WithCache(cache), protocol.WithUserdb(users)))
	masterAddr := serve(protocol.NewMasterServer(users, protocol.WithMasterPassdbs(chain), protocol.WithMasterCache(cache)))
	login, err := loginauth.Dial(clientAddr, nil, loginauth.OptionsFrom(config.Defaults().AuthClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = login.Close() })
	master, err := authclient.DialWaiting(ctx, masterAddr, nil, 2*time.Second, authclient.SettingsFrom(config.Defaults().AuthClient))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	ts := httptest.NewServer(backendapi.New(backendapi.Options{AuthClient: master, LoginAuth: login}).Handler())
	t.Cleanup(ts.Close)
	old := backendAPIURL
	backendAPIURL = ts.URL
	t.Cleanup(func() { backendAPIURL = old })
}

func withPasswordInput(t *testing.T, in string) {
	t.Helper()
	old := stdin
	stdin = strings.NewReader(in)
	t.Cleanup(func() { stdin = old })
}

func exitCodeOf(err error) int {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	return -1
}

// The password comes from standard input; a right one prints the fields with
// the secret one empty, a wrong one exits 77.
func TestAuthTestCommand(t *testing.T) {
	diagAPI(t)
	withPasswordInput(t, "pw1\n")
	out := mustYarctl(t, "auth", "test", "alice@a.test", "-x", "service=pop3")
	for _, want := range []string{"passdb: alice@a.test auth succeeded", "  proxy=y", "  pass="} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q lacks %q", out, want)
		}
	}
	if strings.Contains(out, "hidden-value") {
		t.Errorf("output carries the secret: %q", out)
	}
	withPasswordInput(t, "wrong\n")
	if out, err := yarctl(t, "auth", "test", "alice@a.test"); exitCodeOf(err) != exitAuthFailed || !strings.Contains(out, "auth failed") {
		t.Errorf("wrong password: %q %v, want exit 77", out, err)
	}
	withPasswordInput(t, "")
	if _, err := yarctl(t, "auth", "test", "alice@a.test"); err == nil || !strings.Contains(err.Error(), "no password") {
		t.Errorf("no stdin: %v", err)
	}
	if _, err := yarctl(t, "auth", "test", "alice@a.test", "-x", "nokey"); err == nil {
		t.Error("a -x without = was accepted")
	}
}

func TestAuthLoginCommand(t *testing.T) {
	diagAPI(t)
	withPasswordInput(t, "pw1\n")
	out := mustYarctl(t, "auth", "login", "alice@a.test")
	if !strings.Contains(out, "userdb:\n  home=/home/alice") {
		t.Errorf("output %q lacks the userdb", out)
	}
}

func TestAuthLookupCommand(t *testing.T) {
	diagAPI(t)
	out := mustYarctl(t, "auth", "lookup", "bob@a.test")
	if !strings.Contains(out, "password={SHA512-CRYPT}") || strings.Contains(out, "$6$") {
		t.Errorf("bob: %q, want the scheme alone", out)
	}
	if out := mustYarctl(t, "auth", "lookup", "*@a.test", "--field", "password"); out != "{PLAIN}\n{SHA512-CRYPT}" && out != "{SHA512-CRYPT}\n{PLAIN}" {
		t.Errorf("mask with --field: %q", out)
	}
	if out := mustYarctl(t, "auth", "lookup", "alice@a.test"); !strings.Contains(out, "pass=(hidden)") {
		t.Errorf("alice: %q, want pass hidden", out)
	}
	if _, err := yarctl(t, "auth", "lookup", "nobody@a.test"); exitCodeOf(err) != exitUnknownUser {
		t.Errorf("unknown user: %v, want exit 67", err)
	}
}

func TestAuthCacheStatusCommand(t *testing.T) {
	diagAPI(t)
	withPasswordInput(t, "pw1\n")
	mustYarctl(t, "auth", "test", "alice@a.test")
	out := mustYarctl(t, "auth", "cache", "status", "--reset")
	host, _ := os.Hostname()
	if !strings.HasPrefix(out, "pod="+host+"\n") || !strings.Contains(out, "misses=1") || !strings.Contains(out, "pos_entries=1") {
		t.Errorf("status: %q", out)
	}
	if out := mustYarctl(t, "auth", "cache", "status"); !strings.Contains(out, "misses=0") || !strings.Contains(out, "pos_entries=1") {
		t.Errorf("after reset: %q", out)
	}
}

// Without an auth service behind backend-api the tests answer 503: exit 75.
func TestAuthTestWithoutTheService(t *testing.T) {
	ts := httptest.NewServer(backendapi.New(backendapi.Options{}).Handler())
	t.Cleanup(ts.Close)
	old := backendAPIURL
	backendAPIURL = ts.URL
	t.Cleanup(func() { backendAPIURL = old })
	withPasswordInput(t, "pw\n")
	if _, err := yarctl(t, "auth", "test", "alice@a.test"); exitCodeOf(err) != exitTempFail {
		t.Errorf("%v, want exit 75", err)
	}
}

func TestGlobMatch(t *testing.T) {
	for _, tc := range []struct {
		p, s string
		want bool
	}{{"*@a.test", "alice@a.test", true}, {"a?ice@*", "alice@b", true}, {"*@a.test", "alice@b.test", false}, {"bob", "bob", true}, {"b?", "b", false}} {
		if got := globMatch(tc.p, tc.s); got != tc.want {
			t.Errorf("globMatch(%q, %q) = %v", tc.p, tc.s, got)
		}
	}
}

// user info with a mask answers every listed user that matches, and --field
// prints one value per user, top-level or from the userdb.
func TestUserInfoMaskAndField(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			User string `json:"user"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch r.URL.Path {
		case "/api/backend/user/iterate":
			_, _ = w.Write([]byte(`{"users":["alice@a.test","bob@a.test","carol@b.test"]}`))
		case "/api/backend/user/info":
			_, _ = w.Write([]byte(`{"username":"` + req.User + `","home":"/h/` + req.User + `","userdb":{"quota_rule":"*:storage=1G"}}`))
		}
	}))
	t.Cleanup(ts.Close)
	old := backendAPIURL
	backendAPIURL = ts.URL
	t.Cleanup(func() { backendAPIURL = old })
	if out := mustYarctl(t, "backend", "user", "info", "*@a.test", "--field", "home"); out != "/h/alice@a.test\n/h/bob@a.test" {
		t.Errorf("home of the mask: %q", out)
	}
	if out := mustYarctl(t, "backend", "user", "info", "carol@b.test", "--field", "quota_rule"); out != "*:storage=1G" {
		t.Errorf("userdb field: %q", out)
	}
	if _, err := yarctl(t, "backend", "user", "info", "carol@b.test", "--field", "nosuch"); err == nil {
		t.Error("an unknown field was printed")
	}
}

type fakeTTY struct{ read bool }

func (fakeTTY) IsTerminal(int) bool { return true }
func (f *fakeTTY) ReadPassword(int) ([]byte, error) {
	f.read = true
	return []byte("from-tty"), nil
}

// On a terminal the password is read through the echo-off path, not as a line.
func TestReadPasswordUsesTheTerminalPath(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	_, _ = w.WriteString("from-line\n")
	oldIn, oldTTY := stdin, tty
	f := &fakeTTY{}
	stdin, tty = r, f
	t.Cleanup(func() { stdin, tty = oldIn, oldTTY })
	got, err := readPassword("")
	if err != nil || got != "from-tty" || !f.read {
		t.Fatalf("got %q %v, read through the terminal %v", got, err, f.read)
	}
}

// A redis cache prints the pod's counters and says why there are no entries.
func TestAuthCacheStatusOnASharedCache(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"pod":"auth-1","entries_shared":true,"hits":3,"misses":1,"hit_ratio_percent":75}`))
	}))
	t.Cleanup(ts.Close)
	old := backendAPIURL
	backendAPIURL = ts.URL
	t.Cleanup(func() { backendAPIURL = old })
	out := mustYarctl(t, "auth", "cache", "status")
	if !strings.HasPrefix(out, "pod=auth-1\nhits=3\nmisses=1\nhit_ratio_percent=75\nentries: shared") || strings.Contains(out, "pos_entries") {
		t.Errorf("output %q", out)
	}
}
