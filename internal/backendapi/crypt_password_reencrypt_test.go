package backendapi

import (
	"net/http"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Under user_key: password every direction that opens a sealed body is
// refused with the text of §14.4, before any job starts: global → folder and
// key → active (keys: folder), folder → global (keys: global), and to plain
// (MAILCRYPT §14.8, §14.9).
func TestPasswordModeRefusesTheDirections(t *testing.T) {
	f := newFormsRig(t, "password")
	g, _ := age.GenerateX25519Identity()
	for _, c := range []struct {
		name string
		l    *mailcrypt.Layer
		body map[string]any
	}{
		{"global → folder and key → active", f.layer("password", false), map[string]any{"to": "age"}},
		{"to plain", f.layer("password", false), map[string]any{"to": "plain"}},
		{"folder → global", f.globalLayer(g, "password", true), map[string]any{"to": "age"}},
	} {
		code, out := f.apiOver(c.l)("/api/backend/crypt/reencrypt", c.body)
		if code != http.StatusConflict || !strings.Contains(out, "password mode: the user's key opens only with the password") {
			t.Errorf("%s: %d %s", c.name, code, out)
		}
	}
	if code, out := f.apiOver(f.layer("password", false))("/api/backend/crypt/reencrypt", map[string]any{"to": "plain", "from": "plain"}); code != http.StatusBadRequest {
		t.Errorf("from plain to plain: %d %s", code, out)
	}
}

// Plain → sealed runs under user_key: password with no key held (MAILCRYPT
// §14.4, §14.9): plaintext goes to the folder's key, a folder with no key
// gets one, mail sealed before is left; the owner reads all of it with the
// password; on mdbox a shared plaintext record is split per folder.
func TestPasswordModeSealsPlainMail(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := newFormsRigOn(t, driver, "password")
			plain := mailcrypt.New(mailcrypt.Options{})
			saveWith(t, f.backend(plain), f.info, "Subject: plain\r\n\r\nstored in the clear\r\n")
			folders := []string{"INBOX", "Work"}
			if driver == "mdbox" {
				f.copyShared(plain, f.metas("INBOX")[1], "Work")
			} else {
				saveIn(t, f.backend(plain), f.info, "Work", "Subject: plain\r\n\r\nstored in the clear\r\n")
			}
			_, before := f.bodies(f.layer("password", false), "pw")

			l := f.layer("password", false)
			ts := f.serverOver(l)
			if code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "",
				map[string]any{"user": "alice@example.com", "to": "age", "from": "plain"}); code != http.StatusAccepted {
				t.Fatalf("plain → sealed: %d %s", code, out)
			}
			v := pollCryptJob(t, ts.URL, "alice@example.com")
			want := 2
			if driver == "mdbox" {
				want++ // the old record, left with no reference, sealed too
			}
			if v.Failed != 0 || v.Rewritten != want {
				t.Fatalf("plain → sealed: %+v", v)
			}
			text, after := f.bodies(f.layer("password", false), "pw")
			if !strings.Contains(text[0], "sealed before the form") || !strings.Contains(text[1], "stored in the clear") {
				t.Fatalf("INBOX with the password after the run: %q", text)
			}
			if string(before[0]) != string(after[0]) {
				t.Fatal("mail sealed before the run was rewritten")
			}
			for _, name := range folders {
				ms := f.metas(name)
				m := ms[len(ms)-1]
				raw := f.raw(f.layer("password", false), name, m)
				if mailcrypt.Classify(raw) != mailcrypt.Age || stanzas(t, raw) != 1 {
					t.Fatalf("%s: stored %q", name, raw[:min(len(raw), 30)])
				}
				if got := f.readWithPassword(name, m); !strings.Contains(got, "stored in the clear") {
					t.Fatalf("%s with the password: %q", name, got)
				}
			}
		})
	}
}

// readWithPassword is message m of folder read by a session that unlocked
// the user's key with the login password.
func (f *formsRig) readWithPassword(name string, m *mailbox.MessageMeta) string {
	f.t.Helper()
	l := f.layer("password", false)
	b := f.backend(l).OpenUser(f.info)
	defer b.Close() //nolint:errcheck
	rel, err := b.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}).UnlockUser([]byte("pw"), false)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rel()
	return f.textThrough(b, name, m)
}

// A user with no key yet under user_key: password is skipped and counted:
// the first login makes the key, and nothing is sealed until then.
func TestPasswordModeSkipsAUserWithoutAKey(t *testing.T) {
	f := newFormsRig(t, "password")
	resolver := &mailbox.Resolver{Root: f.storeTop(), HomeTemplate: "%d/%n"}
	bob, _ := resolver.UserInfo("bob@example.com", "")
	saveWith(t, f.backend(mailcrypt.New(mailcrypt.Options{})), bob, "Subject: plain\r\n\r\nbob's mail\r\n")
	ts := f.serverOver(f.layer("password", false))
	if code, out := doJSON(t, ts, http.MethodPost, "/api/backend/crypt/reencrypt", "",
		map[string]any{"user": "bob@example.com", "to": "age", "from": "plain"}); code != http.StatusAccepted {
		t.Fatalf("start: %d %s", code, out)
	}
	v := waitCryptJob(t, ts.URL, "bob@example.com")
	if v.State != "skipped" || !strings.Contains(v.Error, "no user key yet") || v.Rewritten != 0 {
		t.Fatalf("a user without a key: %+v", v)
	}
}
