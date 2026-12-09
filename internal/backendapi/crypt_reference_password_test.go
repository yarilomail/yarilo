package backendapi

import (
	"bufio"
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream/refkeytest"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// referenceUser is alice of a forms rig under password with, beside her own
// mail, one message the reference sealed to a folder key of hers, that key
// and her reference user key imported, the user key under her login
// password "pw".
type referenceUser struct {
	*formsRig
	plainSHA string
}

func newReferenceUser(t *testing.T) *referenceUser {
	t.Helper()
	f := newFormsRig(t, "password")
	dir := filepath.Join("..", "mailcrypt", "refstream", "testdata", "reference")
	stream, err := os.ReadFile(filepath.Join(dir, "prime256v1-gcm-1000.bin"))
	if err != nil {
		t.Fatal(err)
	}
	pemKey, _ := os.ReadFile(filepath.Join(dir, "prime256v1.pem"))
	folder, err := refstream.ParsePrivateKeyPEM(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	var sha string
	mf, _ := os.Open(filepath.Join(dir, "MANIFEST"))
	sc := bufio.NewScanner(mf)
	for sc.Scan() {
		if fs := strings.Fields(sc.Text()); len(fs) == 3 && fs[0] == "prime256v1-gcm-1000.bin" {
			sha = fs[2]
		}
	}
	mf.Close() //nolint:errcheck
	user, _ := ecdh.P256().GenerateKey(rand.Reader)
	ring := f.layer("password", true).KeyRing()
	if _, err := ring.ImportReference(mailcrypt.FolderRef{User: "alice@example.com", Root: f.root},
		map[string]string{refkeytest.ID(user.PublicKey()): refkeytest.Private(user, []byte("pw"), nil, false)},
		[]mailcrypt.ReferenceFolder{{Dir: f.inbox, Keys: map[string]string{
			refkeytest.ID(folder.PublicKey()): refkeytest.Private(folder, nil, user.PublicKey(), false)}}}); err != nil {
		t.Fatal(err)
	}
	// The reference's message, as it lies on the reference's disk: a body of
	// the same length saved, then its bytes replaced on disk.
	marker := "Subject: the reference's\r\n\r\n"
	saveWith(t, maildir.New(), f.info, marker+strings.Repeat("x", len(stream)-len(marker)))
	planted := 0
	_ = filepath.WalkDir(f.info.Home, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if b, rerr := os.ReadFile(p); rerr == nil && bytes.HasPrefix(b, []byte(marker)) {
				if werr := os.WriteFile(p, stream, 0o600); werr == nil {
					planted++
				}
			}
		}
		return nil
	})
	if planted != 1 {
		t.Fatalf("%d bodies planted", planted)
	}
	return &referenceUser{formsRig: f, plainSHA: sha}
}

// readsReference reports whether the reference's message reads, through a
// fresh layer of mode, after a login with password under password.
func (r *referenceUser) readsReference(mode, password string) bool {
	r.t.Helper()
	b := r.backend(r.layer(mode, mode != "password")).OpenUser(r.info)
	defer b.Close() //nolint:errcheck
	if mode == "password" {
		rel, err := b.(interface {
			UnlockUser([]byte, bool) (func(), error)
		}).UnlockUser([]byte(password), false)
		if err != nil {
			return false
		}
		defer rel()
	}
	idx := file.New().OpenUser(r.info)
	defer idx.Close() //nolint:errcheck
	folder, _ := idx.OpenFolder("INBOX", 0)
	msgs, _ := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if len(msgs) != 2 {
		r.t.Fatalf("%d messages", len(msgs))
	}
	rc, err := mailboxbaseOpen(b, idx).OpenMessage("INBOX", msgs[1])
	if err != nil {
		return false
	}
	defer rc.Close() //nolint:errcheck
	got, err := io.ReadAll(rc)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(got)
	return hex.EncodeToString(sum[:]) == r.plainSHA
}

// The password route carries an imported password key with the user's own:
// after a change the old mail reads with the new password and not with the
// old; a wrong old password changes nothing in the file (reviewer,
// 2026-12-09, #2866).
func TestThePasswordRouteCarriesTheReferencesPasswordKey(t *testing.T) {
	r := newReferenceUser(t)
	if !r.readsReference("password", "pw") {
		t.Fatal("before any change the login password does not read the reference's mail")
	}
	post := r.api(true)
	before, _ := os.ReadFile(filepath.Join(r.root, "yarilo-crypt-user"))
	if code, out := post(map[string]any{"old": "wrong", "new": "new-pw"}); code != http.StatusForbidden {
		t.Fatalf("a wrong old password: %d %s", code, out)
	}
	if after, _ := os.ReadFile(filepath.Join(r.root, "yarilo-crypt-user")); !bytes.Equal(before, after) {
		t.Fatal("a wrong old password changed the user key file")
	}
	if code, out := post(map[string]any{"old": "pw", "new": "new-pw"}); code != http.StatusOK {
		t.Fatalf("the change: %d %s", code, out)
	}
	if !r.readsReference("password", "new-pw") || r.readsReference("password", "pw") {
		t.Fatal("after the change the new password does not read the reference's mail, or the old one does")
	}
	if !r.reads("password", "new-pw") {
		t.Fatal("our own mail does not read with the new password")
	}
}

// Clear, then key → active, then protect: the reference's mail moves to our
// keys under the server key, and reads with the new password after.
func TestClearMovesTheReferencesMailToOurKeys(t *testing.T) {
	r := newReferenceUser(t)
	post := r.api(true)
	if code, out := post(map[string]any{"old": "pw", "clear": true}); code != http.StatusOK {
		t.Fatalf("clear: %d %s", code, out)
	}
	if !r.readsReference("server", "") {
		t.Fatal("after clear the server key does not read the reference's mail")
	}
	cleared, _ := keyfile.ReadUser(r.root)
	for _, k := range cleared.Keys {
		if k.IsReference() && (k.Protection != "server" || strings.HasPrefix(k.Private, "2:")) {
			t.Fatalf("after clear the imported key is %q, plain %v", k.Protection, strings.HasPrefix(k.Private, "2:"))
		}
	}
	job := r.reencrypt(r.layer("server", true))
	if job.State != "done" || job.Rewritten < 1 || job.Failed != 0 {
		t.Fatalf("key → active: %+v", job)
	}
	if code, out := post(map[string]any{"new": "pw2"}); code != http.StatusOK {
		t.Fatalf("protect: %d %s", code, out)
	}
	if !r.readsReference("password", "pw2") {
		t.Fatal("after protect the new password does not read the moved mail")
	}
	u, err := keyfile.ReadUser(r.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range u.Keys {
		if k.IsReference() && k.Protection != "password" {
			t.Fatalf("after protect the imported key is under %q", k.Protection)
		}
	}
	// The mail is ours now: no body in the reference's format is left.
	left := 0
	_ = filepath.WalkDir(r.info.Home, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if b, rerr := os.ReadFile(p); rerr == nil && bytes.HasPrefix(b, refstream.Magic) {
				left++
			}
		}
		return nil
	})
	if left != 0 {
		t.Fatalf("%d bodies still in the reference's format", left)
	}
}

// An imported key under a password other than the login's is left as it
// is by a change: the change goes through, and that key stays locked as an
// old key of ours after a reset.
func TestAChangeLeavesAReferenceKeyOfAnotherPassword(t *testing.T) {
	f := newFormsRig(t, "password")
	user, _ := ecdh.P256().GenerateKey(rand.Reader)
	value := refkeytest.Private(user, []byte("another field"), nil, false)
	ring := f.layer("password", true).KeyRing()
	if _, err := ring.ImportReference(mailcrypt.FolderRef{User: "alice@example.com", Root: f.root},
		map[string]string{refkeytest.ID(user.PublicKey()): value}, nil); err != nil {
		t.Fatal(err)
	}
	if code, out := f.api(true)(map[string]any{"old": "pw", "new": "new-pw"}); code != http.StatusOK {
		t.Fatalf("the change: %d %s", code, out)
	}
	u, _ := keyfile.ReadUser(f.root)
	if k := u.Key(refkeytest.ID(user.PublicKey())); k == nil || k.Private != value {
		t.Fatalf("the other password's key was touched: %+v", k)
	}
}
