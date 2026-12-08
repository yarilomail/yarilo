package backendapi

import (
	"bytes"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
)

// Plain → sealed under keys: folder (MAILCRYPT §14.9): plaintext mail goes to
// its folder's key, a folder with no key getting one first, on the record
// drivers; on mdbox a plaintext record copied into three folders is sealed
// once and its header written per folder, so the three records carry one
// payload, each with its folder's recipient alone.
func TestReencryptSealsPlainMailToFolderKeys(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := newFormsRigOn(t, driver, "server")
			g, _ := age.GenerateX25519Identity()
			plain := mailcrypt.New(mailcrypt.Options{})
			saveWith(t, f.backend(plain), f.info, "Subject: plain\r\n\r\nstored in the clear\r\n")
			folders := []string{"INBOX"}
			if driver == "mdbox" {
				shared := f.metas("INBOX")[1]
				f.copyShared(plain, shared, "A")
				f.copyShared(plain, shared, "B")
				folders = append(folders, "A", "B")
			} else {
				saveIn(t, f.backend(plain), f.info, "Work", "Subject: plain\r\n\r\nstored in the clear\r\n")
				folders = append(folders, "Work")
			}
			// On mdbox the old record, left with no reference, goes to its
			// trailer folder's key too.
			want := len(folders)
			if driver == "mdbox" {
				want++
			}
			folder := f.folderLayer(g)
			if v := f.reencrypt(folder); v.Failed != 0 || v.Rewritten != want {
				t.Fatalf("plain → sealed: %+v", v)
			}
			noGlobal := f.layer("server", true)
			var payloads [][]byte
			for _, name := range folders {
				ms := f.metas(name)
				m := ms[len(ms)-1]
				if text := f.folderTextUID(noGlobal, name, m); !strings.Contains(text, "stored in the clear") {
					t.Fatalf("%s after plain → sealed: %q", name, text)
				}
				raw := f.raw(noGlobal, name, m)
				if mailcrypt.Classify(raw) != mailcrypt.Age || stanzas(t, raw) != 1 {
					t.Fatalf("%s: stored %q", name, raw[:min(len(raw), 30)])
				}
				payloads = append(payloads, payload(t, raw))
			}
			if driver == "mdbox" {
				for i := 1; i < len(payloads); i++ {
					if !bytes.Equal(payloads[0], payloads[i]) {
						t.Fatalf("%s's record was sealed again, not re-wrapped from %s's", folders[i], folders[0])
					}
				}
			}
			if v := f.reencrypt(folder); v.Rewritten != 0 {
				t.Fatalf("a second run rewrote %d", v.Rewritten)
			}
		})
	}
}
