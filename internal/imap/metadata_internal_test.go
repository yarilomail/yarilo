package imap_test

import (
	"context"
	"net"
	"testing"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// internalEntries are entries yarilo keeps for itself in the METADATA dict: the
// crypt user key and any other under vendor/yarilo/pvt.
var internalEntries = []string{"priv/vendor/yarilo/pvt/internal", "priv/vendor/yarilo/pvt/welcome", "priv/vendor/yarilo/pvt/crypt/user-key"}

// No GETMETADATA shows, and no SETMETADATA changes or removes, an entry yarilo
// keeps for itself.
func TestInternalEntriesAreClosedToIMAP(t *testing.T) {
	const user, pass = "user@test.com", "testpass"
	md, err := dict.Open(dict.Config{Driver: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	srv := imapserver.New(imapserver.Options{
		Mailbox: maildir.New(), Index: file.New(),
		Resolver:     &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
		AuthRelay:    authtest.RelayTo(t, &stubPassdb{user: user, pass: pass}),
		MetadataDict: md,
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(ln) //nolint:errcheck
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
	defer func() { c.Logout().Wait() }() //nolint:errcheck

	op := &dict.OpSettings{Username: user}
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
		for _, name := range []string{"/private/vendor/yarilo/pvt/internal", "/private/vendor/yarilo/pvt/welcome", "/private/vendor/yarilo/pvt/crypt/user-key"} {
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
