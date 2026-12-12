package pop3

import (
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// passwordOpts is one backend process under user_key: password over home:
// its own key ring, cold, and a passdb that accepts pass.
func passwordOpts(t *testing.T, home, pass string) (Options, mailbox.MailboxBackend) {
	t.Helper()
	layer := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})})
	mb := maildir.New(maildir.WithCrypt(layer))
	return newTestOpts(t, &mockAuth{users: map[string]string{"u@x": pass}, home: home}, mb, fileindex.New()), mb
}

// Under user_key: password a POP3 login with the password reads its mail; a
// login whose password no longer opens the key answers RETR and TOP with
// -ERR [SYS/TEMP] message key locked, and the password opens it again
// (MAILCRYPT §14.4).
func TestPasswordModePOP3(t *testing.T) {
	home := t.TempDir()

	// The first login makes the key.
	o, mb := passwordOpts(t, home, "p")
	c, r := newPOP3Session(t, o)
	login(t, c, r, "u@x", "p")
	send(t, c, "QUIT")
	readline(t, r)

	// A delivery seals to the folder key, which needs the public half alone.
	info := &mailbox.UserInfo{Username: "u@x", Home: home, Driver: "maildir"}
	box, idx := mb.OpenUser(info), fileindex.New().OpenUser(info)
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatal(err)
	}
	f, err := idx.OpenFolder("INBOX", 1)
	if err != nil {
		t.Fatal(err)
	}
	raw := "From: a@b\r\nSubject: sealed\r\n\r\nthe body\r\n"
	saved, vsize, guid, err := box.Save("INBOX", strings.NewReader(raw), 0, int64(len(raw)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	if err := mailboxbase.RecordSaved(idx, box, f.ID, "INBOX", saved, &mailbox.MessageMeta{Size: uint32(len(raw)), VSize: vsize, GUID: guid}); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	idx.Close() //nolint:errcheck

	retr := func(pass string) string {
		o, _ := passwordOpts(t, home, pass)
		c, r := newPOP3Session(t, o)
		login(t, c, r, "u@x", pass)
		send(t, c, "RETR 1")
		resp := readline(t, r)
		if strings.HasPrefix(resp, "+OK") {
			resp += " " + strings.Join(readUntilDot(t, r), "|")
		}
		send(t, c, "TOP 1 0")
		top := readline(t, r)
		if strings.HasPrefix(top, "+OK") {
			readUntilDot(t, r)
		}
		send(t, c, "QUIT")
		readline(t, r)
		return resp + " / " + top
	}
	if got := retr("changed"); !strings.Contains(got, "-ERR [SYS/TEMP] message key locked") || strings.Count(got, "message key locked") != 2 {
		t.Fatalf("RETR and TOP with a password that does not open the key: %s", got)
	}
	if got := retr("p"); !strings.Contains(got, "the body") {
		t.Fatalf("RETR with the password: %s", got)
	}
}

// A master login by separator brings the master's password: it makes no
// user key with it, and reads nothing (MAILCRYPT §14.4).
func TestAPOP3MasterLoginMakesNoKey(t *testing.T) {
	home := t.TempDir()
	o, _ := passwordOpts(t, home, "p")
	o.AuthRelay = authtest.RelayToMasterBySeparator(t, &mockAuth{users: map[string]string{"u@x": "p"}, home: home},
		"admin", "master-pass", "u@x")
	o.Resolver = &mailbox.Resolver{HomeTemplate: home}
	c, r := newPOP3Session(t, o)
	login(t, c, r, "u@x*admin", "master-pass")
	send(t, c, "QUIT")
	readline(t, r)
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == keyfile.UserFile {
			t.Fatalf("a master login made the user's key: %s", p)
		}
		return nil
	})
}

// A user whose own passdb record carries master_user=yes logs in to their own
// mailbox with their own password: not a master login, and RETR reads
// (MAILCRYPT §14.4).
func TestAPOP3FlaggedMasterReadsTheirOwnMail(t *testing.T) {
	home := t.TempDir()
	o, mb := passwordOpts(t, home, "p")
	o.AuthRelay = authtest.RelayToFlaggedMaster(t, "u@x", "p")
	o.Resolver = &mailbox.Resolver{HomeTemplate: home}
	c, r := newPOP3Session(t, o)
	login(t, c, r, "u@x", "p")
	send(t, c, "QUIT")
	readline(t, r)

	info := &mailbox.UserInfo{Username: "u@x", Home: home, Driver: "maildir"}
	box, idx := mb.OpenUser(info), fileindex.New().OpenUser(info)
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatalf("the first login made no key: %v", err)
	}
	f, err := idx.OpenFolder("INBOX", 1)
	if err != nil {
		t.Fatal(err)
	}
	raw := "From: a@b\r\nSubject: own\r\n\r\nthe body\r\n"
	saved, vsize, guid, err := box.Save("INBOX", strings.NewReader(raw), 0, int64(len(raw)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	if err := mailboxbase.RecordSaved(idx, box, f.ID, "INBOX", saved, &mailbox.MessageMeta{Size: uint32(len(raw)), VSize: vsize, GUID: guid}); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	idx.Close() //nolint:errcheck

	o2, _ := passwordOpts(t, home, "p")
	o2.AuthRelay = authtest.RelayToFlaggedMaster(t, "u@x", "p")
	o2.Resolver = &mailbox.Resolver{HomeTemplate: home}
	c2, r2 := newPOP3Session(t, o2)
	login(t, c2, r2, "u@x", "p")
	send(t, c2, "RETR 1")
	if resp := readline(t, r2); !strings.HasPrefix(resp, "+OK") {
		t.Fatalf("a flagged master's own RETR: %q", resp)
	}
	if body := strings.Join(readUntilDot(t, r2), "|"); !strings.Contains(body, "the body") {
		t.Fatalf("RETR read %q", body)
	}
}

// A backend serving logins itself offers auth.mechanisms: without PLAIN no
// USER and no SASL PLAIN in CAPA, and USER and AUTH PLAIN are refused (#2830).
func TestThePOP3BackendOffersAuthMechanisms(t *testing.T) {
	o := newTestOpts(t, &mockAuth{users: map[string]string{"u@x": "p"}, home: t.TempDir()}, maildir.New(), fileindex.New())
	o.Mechanisms = []string{"SCRAM-SHA-256"}
	c, r := newPOP3Session(t, o)
	send(t, c, "CAPA")
	readline(t, r)
	capa := strings.Join(readUntilDot(t, r), "\n")
	if strings.Contains(capa, "USER") || strings.Contains(capa, "PLAIN") {
		t.Fatalf("CAPA offers PLAIN outside the list:\n%s", capa)
	}
	send(t, c, "USER u@x")
	if l := readline(t, r); !strings.HasPrefix(l, "-ERR") {
		t.Fatalf("USER outside the list: %q", l)
	}
	send(t, c, "AUTH PLAIN AHVAeABw")
	if l := readline(t, r); !strings.HasPrefix(l, "-ERR unsupported mechanism") {
		t.Fatalf("AUTH PLAIN outside the list: %q", l)
	}
}
