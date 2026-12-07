package backendapi

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// globalLayer is the rig's store after the switch to keys: global: new mail
// seals to g, and the folder keys already made read only (MAILCRYPT §14.6).
func (f *formsRig) globalLayer(g *age.X25519Identity, readRing bool) *mailcrypt.Layer {
	o := mailcrypt.Options{Recipients: []age.Recipient{g.Recipient()}, Identities: []age.Identity{g}}
	if readRing {
		o.Ring = mailcrypt.NewRing(mailcrypt.RingOptions{KeyType: keyfile.X25519, UserKey: "server",
			ServerRecipient: f.server.Recipient(), ServerIdentities: []age.Identity{f.server}})
		o.RingReadOnly = true
	}
	return mailcrypt.New(o)
}

// bodies are INBOX's messages read through l: their text and stored bytes.
func (f *formsRig) bodies(l *mailcrypt.Layer) (text []string, raw [][]byte) {
	f.t.Helper()
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	folder, _ := idx.OpenFolder("INBOX", 0)
	msgs, _ := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	for _, m := range msgs {
		rc, err := mailboxbaseOpen(b, idx).OpenMessage("INBOX", m)
		if err != nil {
			text = append(text, "error: "+err.Error())
		} else {
			got, _ := io.ReadAll(rc)
			rc.Close() //nolint:errcheck
			text = append(text, string(got))
		}
		r, err := b.(interface {
			SealedRecord(string, *mailbox.MessageMeta) ([]byte, error)
		}).SealedRecord("INBOX", m)
		if err != nil {
			f.t.Fatal(err)
		}
		raw = append(raw, r)
	}
	return text, raw
}

// stanzaCounter opens nothing and counts the stanzas age hands it.
type stanzaCounter struct{ n int }

func (c *stanzaCounter) Unwrap(s []*age.Stanza) ([]byte, error) {
	c.n = len(s)
	return nil, age.ErrIncorrectIdentity
}

// After the switch to keys: global (MAILCRYPT §14.6): mail sealed to a folder
// key still opens; a save has the global recipient only and makes no folder
// key, in a folder that has keys or in a new one; on all three drivers.
func TestKeysGlobalReadsFolderKeysAndSealsGlobal(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := newFormsRigOn(t, driver, "server")
			g, _ := age.GenerateX25519Identity()

			if text, _ := f.bodies(f.globalLayer(g, false)); strings.Contains(text[0], "sealed before the form") {
				t.Fatal("the folder-keyed message opened without the ring: the test reads nothing")
			}
			l := f.globalLayer(g, true)
			saveWith(t, f.backend(l), f.info, "Subject: after\r\n\r\nsaved under global\r\n")
			// The save path asks for the folder's key first, as IMAP does.
			ens := f.backend(l).OpenUser(f.info)
			if err := ens.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("Fresh"); err != nil {
				t.Fatal(err)
			}
			ens.Close() //nolint:errcheck
			saveIn(t, f.backend(l), f.info, "Fresh", "Subject: fresh\r\n\r\nin a new folder\r\n")
			box := f.backend(l).OpenUser(f.info)
			defer box.Close() //nolint:errcheck

			text, raw := f.bodies(l)
			if len(text) != 2 || !strings.Contains(text[0], "sealed before the form") || !strings.Contains(text[1], "saved under global") {
				t.Fatalf("under keys: global the mail reads %q", text)
			}
			c := &stanzaCounter{}
			hdr, err := age.ExtractHeader(bytes.NewReader(raw[1]))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = age.DecryptHeader(hdr, c)
			if _, err := age.DecryptHeader(hdr, g); err != nil || c.n != 1 {
				t.Fatalf("the save under global: %d stanzas, global key opens it: %v", c.n, err)
			}
			fresh := box.(interface{ CryptFolderDir(string) string }).CryptFolderDir("Fresh")
			if _, err := os.Stat(filepath.Join(fresh, keyfile.FolderFile)); !os.IsNotExist(err) {
				t.Fatalf("a new folder under global got a folder key: %v", err)
			}
			inbox, err := keyfile.ReadFolder(f.inbox)
			if err != nil || inbox == nil || len(inbox.Keys) != 1 {
				t.Fatalf("INBOX's folder keys after a save under global: %+v %v", inbox, err)
			}
		})
	}
}
