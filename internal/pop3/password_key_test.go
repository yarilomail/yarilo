package pop3

import (
	"strings"
	"testing"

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
