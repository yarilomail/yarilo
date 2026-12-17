package imap_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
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

// welcomeServer serves one user with the welcome on, and returns a login
// function and the METADATA dict.
func welcomeServer(t *testing.T, user, pass string) (func() *imapclient.Client, dict.Dict) {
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
	srv := imapserver.New(imapserver.Options{
		Mailbox: maildir.New(), Index: file.New(),
		Resolver:     &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
		AuthRelay:    authtest.RelayTo(t, &stubPassdb{user: user, pass: pass}),
		MetadataDict: md, Locker: locker, Welcome: w,
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	return func() *imapclient.Client {
		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		c := imapclient.New(conn, nil)
		if err := c.WaitGreeting(); err != nil {
			t.Fatal(err)
		}
		if err := c.Login(user, pass).Wait(); err != nil {
			t.Fatal(err)
		}
		return c
	}, md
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
