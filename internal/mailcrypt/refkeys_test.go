package mailcrypt

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream/refkeytest"
)

// referenceStore is one user's store as the reference left it: the user
// key under one protection, the folder key of a served vector wrapped to
// it, and the reference's global key.
type referenceStore struct {
	stream     []byte
	plainSHA   string
	global     *ecdh.PrivateKey
	user       *ecdh.PrivateKey
	folder     *ecdh.PrivateKey
	userKeys   map[string]string
	folderKeys map[string]string
}

func newReferenceStore(t *testing.T, protection string, password []byte) referenceStore {
	t.Helper()
	stream, folder, sha := referenceVector(t)
	global, _ := ecdh.P256().GenerateKey(rand.Reader)
	user, _ := ecdh.P256().GenerateKey(rand.Reader)
	var userAttr string
	switch protection {
	case "none":
		userAttr = refkeytest.Private(user, nil, nil, false)
	case "password":
		userAttr = refkeytest.Private(user, password, nil, false)
	case "key":
		userAttr = refkeytest.Private(user, nil, global.PublicKey(), true)
	}
	return referenceStore{
		stream: stream, plainSHA: sha, global: global, user: user, folder: folder,
		userKeys:   map[string]string{refkeytest.ID(user.PublicKey()): userAttr},
		folderKeys: map[string]string{refkeytest.ID(folder.PublicKey()): refkeytest.Private(folder, nil, user.PublicKey(), false)},
	}
}

func readAllSHA(t *testing.T, l *Layer, body []byte) (string, error) {
	t.Helper()
	o, err := l.Open(bytes.NewReader(body), nil)
	if err != nil {
		return "", err
	}
	defer o.Close()
	b, err := io.ReadAll(o)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// A store served in place under each of the three protections of the
// reference's user key: the import keeps the keys as the reference wrote
// them, and the owner reads the reference's mail in a session (§14.12).
func TestAReferenceStoreServedInPlace(t *testing.T) {
	pw := []byte("login password")
	for _, c := range []struct{ protection, mode string }{
		{"none", "server"}, {"key", "server"}, {"none", "none"}, {"password", "password"},
	} {
		t.Run(c.protection+"/"+c.mode, func(t *testing.T) {
			rs := newReferenceStore(t, c.protection, pw)
			server, _ := age.GenerateX25519Identity()
			ro := RingOptions{KeyType: keyfile.X25519, UserKey: c.mode, Store: &memStore{m: map[string]string{}}, ReferenceKeys: []*ecdh.PrivateKey{rs.global}}
			if c.mode != "none" {
				ro.ServerRecipient, ro.ServerIdentities = server.Recipient(), []age.Identity{server}
			}
			ring := NewRing(ro)
			l := New(Options{Ring: ring, ReferenceKeys: ro.ReferenceKeys})
			root := t.TempDir()
			inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
			os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck

			rep, err := ring.ImportReference(FolderRef{User: "u@x", Root: root}, rs.userKeys,
				[]ReferenceFolder{{Dir: inbox.Dir, Keys: rs.folderKeys}})
			if err != nil {
				t.Fatal(err)
			}
			if rep.UserKeys != 1 || rep.FolderKeys != 1 || len(rep.Refused) != 0 {
				t.Fatalf("import: %+v", rep)
			}
			f, _ := keyfile.ReadFolder(inbox.Dir)
			k := f.Keys[0]
			if !k.IsReference() || k.Private != rs.folderKeys[k.ID] || f.Active == k.ID {
				t.Fatalf("the folder key is not kept as the reference wrote it, unsealed to: %+v active %q", k, f.Active)
			}

			ref := inbox
			if c.mode == "password" {
				id, err := l.UnlockUser(inbox, pw, true)
				if err != nil {
					t.Fatal(err)
				}
				ref.Key, ref.FileKeys = id, l.SessionFileKeys(inbox, pw)
			}
			v, err := l.For(ref)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readAllSHA(t, v, rs.stream)
			if err != nil || got != rs.plainSHA {
				t.Fatalf("the owner's session reads %s, %v", got, err)
			}
			if c.mode == "password" {
				// Another session of the user, with no password, reads nothing.
				bare, err := l.For(inbox)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := readAllSHA(t, bare, rs.stream); err == nil {
					t.Fatal("a session without the password read the reference's mail")
				}
			}
			// A second import writes nothing twice.
			rep, err = ring.ImportReference(FolderRef{User: "u@x", Root: root}, rs.userKeys,
				[]ReferenceFolder{{Dir: inbox.Dir, Keys: rs.folderKeys}})
			if err != nil || rep.UserKeys != 0 || rep.FolderKeys != 0 {
				t.Fatalf("a second import: %+v %v", rep, err)
			}
		})
	}
}

// A user whose reference key a password protects, under user_key: server:
// imported as it is and counted; the mail answers locked (§14.12).
func TestAPasswordReferenceUserUnderServerAnswersLocked(t *testing.T) {
	rs := newReferenceStore(t, "password", []byte("pw"))
	server, _ := age.GenerateX25519Identity()
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})
	l := New(Options{Ring: ring})
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	rep, err := ring.ImportReference(FolderRef{User: "u@x", Root: root}, rs.userKeys,
		[]ReferenceFolder{{Dir: inbox.Dir, Keys: rs.folderKeys}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.PasswordKeys != 1 || rep.UserKeys != 1 {
		t.Fatalf("the password user is not counted: %+v", rep)
	}
	v, err := l.For(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if !v.Locked() {
		t.Fatal("the view of the password user's folder is not locked")
	}
	if _, err := readAllSHA(t, v, rs.stream); !errors.Is(err, ErrUserKeyLocked) {
		t.Fatalf("the password user's reference mail: %v, want locked", err)
	}
	// Our own mail of the folder still seals and opens.
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	v, _ = l.For(inbox)
	if got, err := openView(v, sealOpen(t, v, "ours")); err != nil || got != "ours" {
		t.Fatalf("our own mail beside the locked keys: %q %v", got, err)
	}
}

// The key commands on reference records, as §14.2 lists them: list names
// them with their format, export skips them, re-wrapping leaves them as the
// reference wrapped them, drop removes one with no mail sealed to it and
// refuses while mail is.
func TestKeyCommandsOnReferenceRecords(t *testing.T) {
	rs := newReferenceStore(t, "key", nil)
	server, _ := age.GenerateX25519Identity()
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server},
		ReferenceKeys: []*ecdh.PrivateKey{rs.global}})
	l := New(Options{Ring: ring, ReferenceKeys: []*ecdh.PrivateKey{rs.global}})
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	if _, err := ring.ImportReference(FolderRef{User: "u@x", Root: root}, rs.userKeys,
		[]ReferenceFolder{{Dir: inbox.Dir, Keys: rs.folderKeys}}); err != nil {
		t.Fatal(err)
	}
	if err := l.EnsureFolderKey(inbox); err != nil {
		t.Fatal(err)
	}
	refID := refkeytest.ID(rs.folder.PublicKey())

	ui, err := ring.UserKey(inbox)
	if err != nil {
		t.Fatal(err)
	}
	var listed bool
	for _, k := range ui.Keys {
		if k.Format == keyfile.FormatReference && k.Curve == "P-256" && k.Protection == "key" {
			listed = true
		}
	}
	if !listed || ui.Protection != "server" {
		t.Fatalf("user-key list: %+v", ui)
	}
	fi, err := ring.FolderKeys(inbox.Dir)
	if err != nil || len(fi.Reference) != 1 || fi.Reference[0].ID != refID || fi.Active == refID {
		t.Fatalf("folder-key list: %+v %v", fi, err)
	}

	ex, err := ring.ExportFolderKeys(inbox, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ex {
		if e.ID == refID && (e.Secret != "" || e.NotExported == "") {
			t.Fatalf("a reference key exported: %+v", e)
		}
		if e.ID != refID && e.Secret == "" {
			t.Fatalf("our key not exported: %+v", e)
		}
	}

	before, _ := keyfile.ReadUser(root)
	if _, err := ring.RewrapUserKey(inbox); err != nil {
		t.Fatal(err)
	}
	after, _ := keyfile.ReadUser(root)
	if before.Key(refkeytest.ID(rs.user.PublicKey())).Private != after.Key(refkeytest.ID(rs.user.PublicKey())).Private {
		t.Fatal("a re-wrap rewrote the reference's user key")
	}

	// Drop: refused while the reference's mail is sealed to the key.
	sealed := func(id age.Identity) (int, error) {
		yes, err := SealedTo(bytes.NewReader(rs.stream), id)
		if yes {
			return 1, err
		}
		return 0, err
	}
	var st *SealedToKeyError
	if err := ring.DropFolderKey(inbox, refID, nil, sealed); !errors.As(err, &st) || st.N != 1 {
		t.Fatalf("a drop of a reference key with mail sealed to it: %v", err)
	}
	none := func(age.Identity) (int, error) { return 0, nil }
	if err := ring.DropFolderKey(inbox, refID, nil, none); err != nil {
		t.Fatalf("a drop of a reference key with no mail: %v", err)
	}
	if f, _ := keyfile.ReadFolder(inbox.Dir); len(f.Keys) != 1 || f.Keys[0].IsReference() {
		t.Fatalf("after the drop: %+v", f.Keys)
	}
}

// A reader of a shared folder under password reads the reference's mail
// through the reference's copy: their own, wrapped to their reference user
// key, or the one kept for anyone.
func TestAReaderOpensThroughTheReferenceCopy(t *testing.T) {
	for _, who := range []string{"reader", "anyone"} {
		t.Run(who, func(t *testing.T) {
			rs := newReferenceStore(t, "key", nil)
			readerKey, _ := ecdh.P256().GenerateKey(rand.Reader)
			ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password",
				ReferenceKeys: []*ecdh.PrivateKey{rs.global}})
			l := New(Options{Ring: ring, ReferenceKeys: []*ecdh.PrivateKey{rs.global}})
			ownerRoot, readerRoot := t.TempDir(), t.TempDir()
			shared := FolderRef{User: "o@x", Root: ownerRoot, Dir: filepath.Join(ownerRoot, "Shared")}
			os.MkdirAll(shared.Dir, 0o700) //nolint:errcheck

			c := ReferenceCopy{Grantee: "r@x", KeyID: refkeytest.ID(rs.folder.PublicKey()),
				Value: refkeytest.Private(rs.folder, nil, readerKey.PublicKey(), false)}
			if who == "anyone" {
				c = ReferenceCopy{KeyID: c.KeyID, Value: refkeytest.Private(rs.folder, nil, nil, false)}
			}
			if _, err := ring.ImportReference(FolderRef{User: "o@x", Root: ownerRoot}, rs.userKeys,
				[]ReferenceFolder{{Dir: shared.Dir, Keys: rs.folderKeys, Copies: []ReferenceCopy{c}}}); err != nil {
				t.Fatal(err)
			}
			readerAttr := refkeytest.Private(readerKey, nil, rs.global.PublicKey(), false)
			if _, err := ring.ImportReference(FolderRef{User: "r@x", Root: readerRoot},
				map[string]string{refkeytest.ID(readerKey.PublicKey()): readerAttr}, nil); err != nil {
				t.Fatal(err)
			}
			ref := shared
			ref.Accessor = &Accessor{User: "r@x", Root: readerRoot}
			v, err := l.For(ref)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readAllSHA(t, v, rs.stream)
			if err != nil || got != rs.plainSHA {
				t.Fatalf("the reader reads %s, %v", got, err)
			}
			// Another reader, with no copy, reads nothing.
			ref.Accessor = &Accessor{User: "x@x", Root: t.TempDir()}
			v, err = l.For(ref)
			if who == "reader" {
				if err == nil {
					_, err = readAllSHA(t, v, rs.stream)
				}
				if err == nil {
					t.Fatal("a reader with no copy read the reference's mail")
				}
			}
		})
	}
}

// A view holding a folder's reference keys streams the reference's mail: the
// cache answers by the body alone, and a view without the key would read
// what one with it filled.
func TestAViewWithReferenceFolderKeysBypassesTheCache(t *testing.T) {
	rs := newReferenceStore(t, "password", []byte("pw"))
	cache, err := NewCache(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password"})
	l := New(Options{Ring: ring, Cache: cache})
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	if _, err := ring.ImportReference(FolderRef{User: "u@x", Root: root}, rs.userKeys,
		[]ReferenceFolder{{Dir: inbox.Dir, Keys: rs.folderKeys}}); err != nil {
		t.Fatal(err)
	}
	id, err := l.UnlockUser(inbox, []byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	ref := inbox
	ref.Key, ref.FileKeys = id, l.SessionFileKeys(inbox, []byte("pw"))
	v, _ := l.For(ref)
	if got, err := readAllSHA(t, v, rs.stream); err != nil || got != rs.plainSHA {
		t.Fatalf("the session: %s %v", got, err)
	}
	if cache.Used() != 0 {
		t.Fatalf("the session's plaintext went into the cache: %d bytes", cache.Used())
	}
	bare, _ := l.For(inbox)
	if _, err := readAllSHA(t, bare, rs.stream); !errors.Is(err, ErrUserKeyLocked) {
		t.Fatalf("a view without the key: %v", err)
	}
}

// A reference user key the reference kept unwrapped is wrapped to our server
// key on import, never plain on the mail volume; a rotation of the server
// key moves that layer, and the key still opens its mail.
func TestAnUnwrappedReferenceUserKeyFollowsTheServerKey(t *testing.T) {
	rs := newReferenceStore(t, "none", nil)
	old, _ := age.GenerateX25519Identity()
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: old.Recipient(), ServerIdentities: []age.Identity{old}})
	root := t.TempDir()
	inbox := FolderRef{User: "u@x", Root: root, Dir: filepath.Join(root, "INBOX")}
	os.MkdirAll(inbox.Dir, 0o700) //nolint:errcheck
	if _, err := ring.ImportReference(FolderRef{User: "u@x", Root: root}, rs.userKeys,
		[]ReferenceFolder{{Dir: inbox.Dir, Keys: rs.folderKeys}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(root, keyfile.UserFile))
	for _, v := range rs.userKeys {
		if bytes.Contains(raw, []byte(v)) {
			t.Fatal("the reference's unwrapped user key lies plain in the user key file")
		}
	}
	// The server key rotates: the new one wraps, both open.
	next, _ := age.GenerateX25519Identity()
	ring2 := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: next.Recipient(), ServerIdentities: []age.Identity{next, old}})
	if _, err := ring2.RewrapUserKey(inbox); err != nil {
		t.Fatal(err)
	}
	ring3 := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		ServerRecipient: next.Recipient(), ServerIdentities: []age.Identity{next}})
	v, err := New(Options{Ring: ring3}).For(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readAllSHA(t, v, rs.stream); err != nil || got != rs.plainSHA {
		t.Fatalf("after the rotation, with the new server key alone: %s %v", got, err)
	}
}

// shares sync makes copies of our keys and leaves the reference's copies as
// imported: none of ours is made of a reference key, none of theirs dropped.
func TestSharesSyncKeepsTheReferenceCopies(t *testing.T) {
	rs := newReferenceStore(t, "key", nil)
	readerKey, _ := ecdh.P256().GenerateKey(rand.Reader)
	ring := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password", ReferenceKeys: []*ecdh.PrivateKey{rs.global}})
	l := New(Options{Ring: ring})
	ownerRoot, granteeRoot := t.TempDir(), t.TempDir()
	shared := FolderRef{User: "o@x", Root: ownerRoot, Dir: filepath.Join(ownerRoot, "Shared")}
	os.MkdirAll(shared.Dir, 0o700) //nolint:errcheck
	refCopy := ReferenceCopy{Grantee: "r@x", KeyID: refkeytest.ID(rs.folder.PublicKey()),
		Value: refkeytest.Private(rs.folder, nil, readerKey.PublicKey(), false)}
	if _, err := ring.ImportReference(FolderRef{User: "o@x", Root: ownerRoot}, rs.userKeys,
		[]ReferenceFolder{{Dir: shared.Dir, Keys: rs.folderKeys, Copies: []ReferenceCopy{refCopy}}}); err != nil {
		t.Fatal(err)
	}
	ownerKey, err := l.UnlockUser(shared, []byte("o"), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.UnlockUser(FolderRef{User: "g@x", Root: granteeRoot}, []byte("g"), true); err != nil {
		t.Fatal(err)
	}
	ref := shared
	ref.Key = ownerKey
	if err := l.EnsureFolderKey(ref); err != nil {
		t.Fatal(err)
	}
	g := Grantee{ID: "g@x", Root: granteeRoot}
	if err := ring.SyncShares(ref, []Grantee{g}, map[string]bool{"g@x": true}); err != nil {
		t.Fatal(err)
	}
	f, _ := keyfile.ReadFolder(shared.Dir)
	var ours, theirs int
	for _, sh := range f.Shares {
		switch {
		case sh.Format == keyfile.FormatReference && sh.Grantee == "r@x" && sh.Private == refCopy.Value:
			theirs++
		case sh.Grantee == "g@x" && sh.Key == f.Active:
			ours++
		default:
			t.Fatalf("an unexpected copy: %+v", sh)
		}
	}
	if ours != 1 || theirs != 1 {
		t.Fatalf("copies: ours %d, the reference's %d, want 1 and 1", ours, theirs)
	}
}
