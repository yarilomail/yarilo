package imap_test

import (
	"crypto/ecdh"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// brokenReferenceServer serves INBOX holding one reference body whose last
// chunk tag fails: the header opens, the read stops before the end. tune
// adds what a test needs to the server options.
func brokenReferenceServer(t *testing.T, tune func(*imapserver.Options)) string {
	t.Helper()
	dir := filepath.Join("..", "mailcrypt", "refstream", "testdata", "reference")
	body, err := os.ReadFile(filepath.Join(dir, "X25519-gcm-1000.bin"))
	if err != nil {
		t.Fatal(err)
	}
	pemKey, err := os.ReadFile(filepath.Join(dir, "X25519.pem"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := refstream.ParsePrivateKeyPEM(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	layer := mailcrypt.New(mailcrypt.Options{ReferenceKeys: []*ecdh.PrivateKey{key}})
	root := t.TempDir()
	opts := imapserver.Options{
		Mailbox: maildir.New(maildir.WithCrypt(layer)), Index: file.New(),
		Resolver:  &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
		AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
	}
	if tune != nil {
		tune(&opts)
	}
	srv := imapserver.New(opts)
	ln, _ := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	c := dialRaw(t, ln.Addr().String())
	c.login()
	c.cmd(`SELECT INBOX`)
	c.cmd(`LOGOUT`)
	bad := append([]byte(nil), body...)
	bad[len(bad)-1] ^= 1 // the last chunk's tag: the header still opens
	if err := os.WriteFile(filepath.Join(root, "test.com", "user", "Maildir", "new", "m1"), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	return ln.Addr().String()
}

// A reference body that does not decrypt to its end has no size: FETCH
// answers NO for it, not an OK with an empty body.
func TestFetchOfABodyWithNoSizeIsNO(t *testing.T) {
	c := dialRaw(t, brokenReferenceServer(t, nil))
	c.login()
	c.cmd(`SELECT INBOX`)
	for _, item := range []string{"BODY.PEEK[]", "RFC822", "BODY.PEEK[TEXT]", "BINARY.PEEK[]", "BINARY.SIZE[]"} {
		out := c.cmd(`FETCH 1 (` + item + `)`)
		if strings.Contains(out, "OK FETCH") || strings.Contains(out, "{0}") {
			t.Errorf("%s: %q", item, out)
		}
	}
}

// A body search saved for later reference saves what the search answered:
// a message that did not read to its end matched nothing, and is counted.
// NOT is what tells the two apart: part of a body lacks the text too.
func TestSavedBodySearchLeavesOutABodyThatDoesNotRead(t *testing.T) {
	c := dialRaw(t, brokenReferenceServer(t, nil))
	c.login()
	c.cmd(`SELECT INBOX`)
	before := unreadableCount(t, "search")
	c.cmd(`SEARCH RETURN (SAVE) NOT BODY "no-such-text"`)
	if out := c.cmd(`SEARCH $`); strings.Contains(out, "* SEARCH 1") {
		t.Errorf("the saved set holds the unreadable message: %q", out)
	}
	if unreadableCount(t, "search") <= before {
		t.Error("the unreadable message was not counted")
	}
}

// IMAPSieve does not run a script on part of a body: the FLAG event on a
// message that does not read to its end leaves it where it is.
func TestImapSieveDoesNotRunOnABodyThatDoesNotRead(t *testing.T) {
	scriptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scriptDir, "act.sieve"), []byte(imapSieveScript), 0o600); err != nil {
		t.Fatal(err)
	}
	md, err := dict.Open(dict.Config{Driver: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	addr := brokenReferenceServer(t, func(o *imapserver.Options) {
		o.MetadataDict = md
		o.SieveEngine = sieve.New(config.SieveConfig{
			Enabled: true, MaxRedirects: 32, MaxActions: 32, MaxScriptSize: 65536,
			DefaultName: "yarilo", ImapSieveEnabled: true, ImapSieveScriptDir: scriptDir,
		}, nil, nil, nil)
	})
	c := dialRaw(t, addr)
	c.login()
	c.cmd(`SETMETADATA INBOX (/shared/imapsieve/script "act")`)
	c.cmd(`SELECT INBOX`)
	c.cmd(`STORE 1 +FLAGS (\Seen)`)
	if out := c.cmd(`STATUS Flagged (MESSAGES)`); strings.Contains(out, "MESSAGES 1") {
		t.Errorf("the script ran on a partial body: %q", out)
	}
	if out := c.cmd(`STATUS INBOX (MESSAGES)`); !strings.Contains(out, "MESSAGES 1") {
		t.Errorf("INBOX lost the message: %q", out)
	}
}
