package imap_test

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-sasl"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// internalEntries are the entries yarilo keeps for itself in the METADATA dict.
var internalEntries = []string{welcome.Entry, "priv/vendor/yarilo/pvt/crypt/user-key"}

// welcomeAuth takes one user by password, by the same string as a bearer
// token, and by SCRAM-SHA-256.
type welcomeAuth struct {
	user, pass string
	scram      *sasl.ScramCredentials
}

func (a *welcomeAuth) Authenticate(username, password, _, _ string) (*protocol.AuthResponse, error) {
	if username == a.user && password == a.pass {
		return &protocol.AuthResponse{Result: protocol.AuthOK, Username: username}, nil
	}
	return &protocol.AuthResponse{Result: protocol.AuthFail}, nil
}

func (a *welcomeAuth) LookupSCRAMSha256(user string) (*sasl.ScramCredentials, error) {
	if user == a.user {
		return a.scram, nil
	}
	return nil, nil
}

// welcomeListener serves one user with the welcome and OAuth on, and returns
// the address and the METADATA dict. With proxied every connection comes as
// the login pod hands it over, logged in as user@test.com.
func welcomeListener(t *testing.T, user, pass string, proxied bool) (string, dict.Dict) {
	t.Helper()
	md, err := dict.Open(dict.Config{Driver: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	msgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(msgDir, "default.eml"), []byte("Subject: Welcome %u\n\nHello.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	locker := lockstest.Server(t)()
	w, err := welcome.New(config.WelcomeConfig{MessageFile: filepath.Join(msgDir, "%d.eml"), LockTTL: 30, LockWait: 35}, md, locker)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := sasl.GenerateScramSha256Credentials(pass, sasl.MinScramIterations)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	srv := imapserver.New(imapserver.Options{
		Mailbox: maildir.New(), Index: file.New(),
		Resolver:      &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		AuthRelay:     authtest.RelayTo(t, &welcomeAuth{user: user, pass: pass, scram: creds}),
		OAuth2Enabled: true,
		MetadataDict:  md, Locker: locker, Welcome: w,
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var served net.Listener = ln
	if proxied {
		served = preambleListener{Listener: ln, home: filepath.Join(root, "test.com", "user")}
	}
	go srv.Serve(served) //nolint:errcheck
	return ln.Addr().String(), md
}

// welcomeClient dials addr and reads the greeting.
func welcomeClient(t *testing.T, addr string) *imapclient.Client {
	t.Helper()
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	c := imapclient.New(conn, nil)
	if err := c.WaitGreeting(); err != nil {
		t.Fatal(err)
	}
	return c
}

// welcomeServer serves one user with the welcome on, and returns a login
// function and the METADATA dict.
func welcomeServer(t *testing.T, user, pass string) (func() *imapclient.Client, dict.Dict) {
	t.Helper()
	addr, md := welcomeListener(t, user, pass, false)
	return func() *imapclient.Client {
		c := welcomeClient(t, addr)
		if err := c.Login(user, pass).Wait(); err != nil {
			t.Fatal(err)
		}
		return c
	}, md
}

// Every way to log in on the backend puts the welcome message in: the entry
// says welcomed once the login is answered.
func TestEveryLoginMechanismWelcomes(t *testing.T) {
	const user, pass = "user@test.com", "pw-1"
	for _, tc := range []struct {
		name    string
		proxied bool
		login   func(t *testing.T, addr string)
	}{
		{"login pod", true, func(t *testing.T, addr string) {
			welcomeClient(t, addr)
		}},
		{"LOGIN", false, func(t *testing.T, addr string) {
			if err := welcomeClient(t, addr).Login(user, pass).Wait(); err != nil {
				t.Fatal(err)
			}
		}},
		{"PLAIN", false, func(t *testing.T, addr string) {
			if err := welcomeClient(t, addr).Authenticate(sasl.NewPlainClient("", user, pass)); err != nil {
				t.Fatal(err)
			}
		}},
		{"OAUTHBEARER", false, func(t *testing.T, addr string) {
			c := sasl.NewOAuthBearerClient(&sasl.OAuthBearerOptions{Username: user, Token: pass})
			if err := welcomeClient(t, addr).Authenticate(c); err != nil {
				t.Fatal(err)
			}
		}},
		{"XOAUTH2", false, func(t *testing.T, addr string) {
			if err := welcomeClient(t, addr).Authenticate(xoauth2Client{user: user, token: pass}); err != nil {
				t.Fatal(err)
			}
		}},
		{"SCRAM-SHA-256", false, func(t *testing.T, addr string) {
			conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if ok, err := rawIMAPSCRAM(t, conn, user, pass); err != nil || !ok {
				t.Fatalf("SCRAM login: %v, %v", ok, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, md := welcomeListener(t, user, pass, tc.proxied)
			tc.login(t, addr)
			v, found, err := md.Lookup(context.Background(), &dict.OpSettings{Username: user}, welcome.Entry)
			if err != nil || !found || !strings.HasPrefix(string(v[0]), "welcomed ") {
				t.Fatalf("welcome entry after %s: %q, %v, %v; want welcomed", tc.name, v, found, err)
			}
		})
	}
}

// The first login finds the welcome message in INBOX; the next finds still one.
func TestTheFirstLoginFindsTheWelcomeMessage(t *testing.T) {
	login, md := welcomeServer(t, "new@test.com", "pw")
	for i := range 2 {
		c := login()
		data, err := c.Select("INBOX", nil).Wait()
		if err != nil {
			t.Fatal(err)
		}
		if data.NumMessages != 1 {
			t.Errorf("login %d: %d messages, want 1", i+1, data.NumMessages)
		}
		c.Logout().Wait() //nolint:errcheck
	}
	v, found, err := md.Lookup(context.Background(), &dict.OpSettings{Username: "new@test.com"}, welcome.Entry)
	if err != nil || !found || len(v) == 0 {
		t.Fatalf("no welcome entry: %v, %v", found, err)
	}
}

// No GETMETADATA shows, and no SETMETADATA changes or removes, an entry yarilo
// keeps for itself.
func TestInternalEntriesAreClosedToIMAP(t *testing.T) {
	login, md := welcomeServer(t, "u@test.com", "pw")
	c := login()
	defer func() { c.Logout().Wait() }() //nolint:errcheck
	op := &dict.OpSettings{Username: "u@test.com"}
	seed := func() {
		tx, err := md.Begin(context.Background(), op)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range internalEntries {
			if err := tx.Set(k, []byte("kept")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	seed()

	for _, box := range []string{"", "INBOX"} {
		for _, root := range []string{"/private", "/shared", "/private/vendor", "/private/vendor/yarilo/pvt"} {
			got, err := c.GetMetadata(box, []string{root}, &imaplib.GetMetadataOptions{Depth: imaplib.GetMetadataDepthInfinity}).Wait()
			if err != nil {
				continue
			}
			for name, v := range got.Entries {
				if v != nil && string(*v) == "kept" {
					t.Errorf("GETMETADATA %q %s shows %s", box, root, name)
				}
			}
		}
		for _, name := range []string{"/private/vendor/yarilo/pvt/welcome", "/private/vendor/yarilo/pvt/crypt/user-key"} {
			got, err := c.GetMetadata(box, []string{name}, nil).Wait()
			if err == nil && got.Entries[name] != nil {
				t.Errorf("GETMETADATA %q %s reads %q", box, name, *got.Entries[name])
			}
			forged := []byte("forged")
			_ = c.SetMetadata(box, map[string]*[]byte{name: &forged}).Wait()
			_ = c.SetMetadata(box, map[string]*[]byte{name: nil}).Wait()
		}
	}
	for _, k := range internalEntries {
		v, found, err := md.Lookup(context.Background(), op, k)
		if err != nil || !found || string(v[0]) != "kept" {
			t.Errorf("%s after the client's writes: %q, %v, %v; want it kept", k, v, found, err)
		}
	}
}
