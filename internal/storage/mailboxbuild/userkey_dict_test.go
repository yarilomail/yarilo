package mailboxbuild

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// dictRig is a process built from config as the binaries build one: keys:
// folder under userKey, the METADATA dict a file at dictPath, given to the
// crypt layer with SetMetadataDict.
type dictRig struct {
	t    *testing.T
	sc   config.StorageConfig
	root string
}

func newDictRig(t *testing.T, userKey, dictPath string) *dictRig {
	t.Helper()
	dir := t.TempDir()
	server, _ := age.GenerateX25519Identity()
	write := func(name, data string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := config.Defaults()
	sc := cfg.Storage
	sc.MailCrypt.Write, sc.MailCrypt.PublicKey, sc.MailCrypt.PrivateKeys = "age", "", ""
	sc.MailCrypt.Keys, sc.MailCrypt.KeyType, sc.MailCrypt.UserKey = "folder", keyfile.X25519, userKey
	sc.MailCrypt.ServerPublicKey = write("spub", server.Recipient().String())
	sc.MailCrypt.ServerPrivateKeys = write("spriv", server.String())
	sc.MailCrypt.PasswordDerivations = 1
	sc.MailTempDir = filepath.Join(dir, "tmp")
	root := filepath.Join(dir, "mail")
	sc.MaildirRoot = root
	cfg.Storage = sc
	if dictPath != "" {
		cfg.Dicts = map[string]config.DictConfig{"metadata": {Driver: "file", Settings: map[string]any{"path": dictPath}}}
		d, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": dictPath}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		SetMetadataDict(cfg, d)
	} else {
		SetMetadataDict(cfg, nil)
	}
	t.Cleanup(func() { SetMetadataDict(&config.Config{}, nil) })
	return &dictRig{t: t, sc: sc, root: root}
}

// deliver saves one message for user into INBOX the way LMTP does: a
// delivery's Ops, no session, no password; the user's home is never
// handed to the dict.
func (r *dictRig) deliver(driver, user, body string) (*mailbox.UserInfo, error) {
	r.t.Helper()
	info := &mailbox.UserInfo{Username: user, Home: filepath.Join(r.root, user), Driver: driver, Separator: "/"}
	be := ByDriver(driver, r.sc, lockstest.Server(r.t)())
	store := be.OpenUser(info)
	if err := store.Init(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = store.Close() })
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	o := mailops.NewDelivery(mailops.Config{Protocol: "lmtp"}, box, info)
	_, err := o.Save(box, "INBOX", nil, mailops.SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))})
	return info, err
}

// read opens INBOX's first message of info as its owner, through a fresh
// store of the same process.
func (r *dictRig) read(driver string, info *mailbox.UserInfo) (string, error) {
	r.t.Helper()
	store := ByDriver(driver, r.sc, lockstest.Server(r.t)()).OpenUser(info)
	r.t.Cleanup(func() { _ = store.Close() })
	idx := file.New().OpenUser(info)
	r.t.Cleanup(func() { _ = idx.Close() })
	f, err := idx.OpenFolder("INBOX", 0)
	if err != nil {
		return "", err
	}
	msgs, err := idx.GetMessages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(msgs) == 0 {
		return "", errors.Join(err, errors.New("no message"))
	}
	rc, err := mailboxbase.Open(store, idx).OpenMessage("INBOX", msgs[0])
	if err != nil {
		return "", err
	}
	defer rc.Close() //nolint:errcheck
	b, err := io.ReadAll(rc)
	return string(b), err
}

func (r *dictRig) userKeyFile(info *mailbox.UserInfo, driver string) bool {
	r.t.Helper()
	store := ByDriver(driver, r.sc, lockstest.Server(r.t)()).OpenUser(info)
	defer store.Close() //nolint:errcheck
	root := mailbox.Driver(store).(interface{ StoreRoot() string }).StoreRoot()
	_, err := os.Stat(filepath.Join(root, keyfile.UserFile))
	return err == nil
}

// The METADATA dict a file in the user's home (%h, as on the stand) cannot
// keep user keys, so the ring reads none from it: the first delivery to a new
// user under keys: folder makes the key and seals (user_key: server), or is
// deferred for the first login (user_key: password), on all three drivers;
// it never fails on the dict's want of a home (docs-internal#397).
func TestTheFirstDeliveryUnderFolderKeysDoesNotAskAHomeDict(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		for _, mode := range []string{"server", "password"} {
			t.Run(driver+"/"+mode, func(t *testing.T) {
				r := newDictRig(t, mode, "%h/yarilo-metadata.json")
				info, err := r.deliver(driver, "new@d.test", "Subject: s\r\n\r\nthe first delivery\r\n")
				if mode == "password" {
					if !errors.Is(err, mailcrypt.ErrNoUserKey) {
						t.Fatalf("the first delivery under password: %v, want the deferral for the first login", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("the first delivery: %v", err)
				}
				if got, err := r.read(driver, info); err != nil || !strings.Contains(got, "the first delivery") {
					t.Fatalf("the owner reads %q, %v", got, err)
				}
			})
		}
	}
}

// failingReads is a fit dict whose reads fail; its writes are counted.
type failingReads struct {
	dict.Dict
	begun int
}

var errDictRead = errors.New("the dict cannot be read")

func (f *failingReads) Lookup(context.Context, *dict.OpSettings, string) ([][]byte, bool, error) {
	return nil, false, errDictRead
}

func (f *failingReads) Begin(ctx context.Context, set *dict.OpSettings) (dict.Tx, error) {
	f.begun++
	return f.Dict.Begin(ctx, set)
}

// A fit dict that fails a read is an error, not a missing key: the delivery
// fails with it (LMTP answers 451), and no user key is made, in the key file
// or in the dict.
func TestAFailingFitDictMakesNoKey(t *testing.T) {
	dictPath := filepath.Join(t.TempDir(), "metadata.json")
	r := newDictRig(t, "server", dictPath)
	cfg := config.Defaults()
	cfg.Storage = r.sc
	cfg.Dicts = map[string]config.DictConfig{"metadata": {Driver: "file", Settings: map[string]any{"path": dictPath}}}
	real, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": dictPath}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = real.Close() })
	failing := &failingReads{Dict: real}
	SetMetadataDict(cfg, failing)
	info, err := r.deliver("maildir", "new@d.test", "Subject: s\r\n\r\nbody\r\n")
	if !errors.Is(err, errDictRead) {
		t.Fatalf("a delivery over a dict that fails its read: %v, want that failure", err)
	}
	if r.userKeyFile(info, "maildir") || failing.begun != 0 {
		t.Fatalf("a failing dict let a user key be made: key file %v, dict writes %d", r.userKeyFile(info, "maildir"), failing.begun)
	}
}

// A user whose key is a none key in a fit dict is read under user_key:
// server: the key is taken from the dict, no user key file is made.
func TestANoneKeyInAFitDictReadsUnderServer(t *testing.T) {
	dictPath := filepath.Join(t.TempDir(), "metadata.json")
	r := newDictRig(t, "none", dictPath)
	if _, err := r.deliver("maildir", "old@d.test", "Subject: s\r\n\r\nsealed under none\r\n"); err != nil {
		t.Fatalf("a delivery under none: %v", err)
	}
	s := newDictRig(t, "server", dictPath)
	s.sc.MaildirRoot, s.root = r.sc.MaildirRoot, r.root
	info := &mailbox.UserInfo{Username: "old@d.test", Home: filepath.Join(r.root, "old@d.test"), Driver: "maildir", Separator: "/"}
	if got, err := s.read("maildir", info); err != nil || !strings.Contains(got, "sealed under none") {
		t.Fatalf("under server the none key in the dict reads: %q, %v", got, err)
	}
	if s.userKeyFile(info, "maildir") {
		t.Fatal("reading under server made a user key file")
	}
	_ = bytes.MinRead
}

// An unfit dict takes no user key: Set refuses with why, Get finds none and
// Delete has nothing to do. A clear under user_key: server with no server key
// would otherwise put the key in the user's home, on the mail volume.
func TestAnUnfitDictTakesNoKey(t *testing.T) {
	newDictRig(t, "server", "%h/yarilo-metadata.json")
	var s metadataUserKeys
	if err := s.Set("u@d.test", "AGE-SECRET-KEY-1X"); err == nil || !strings.Contains(err.Error(), "user's home") {
		t.Fatalf("Set into an unfit dict: %v", err)
	}
	if _, ok, err := s.Get("u@d.test"); ok || err != nil {
		t.Fatalf("Get from an unfit dict: %v %v", ok, err)
	}
	if err := s.Delete("u@d.test"); err != nil {
		t.Fatalf("Delete from an unfit dict: %v", err)
	}
}

// The JMAP upload's key steps, as upload.go takes them for a user with no
// key yet: EnsureUserKey under the owner's lock, then ForUser, the view its
// blobs are sealed with. With the dict in the user's home neither asks it.
func TestAnUploadsKeyStepsDoNotAskAHomeDict(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			r := newDictRig(t, "server", "%h/yarilo-metadata.json")
			info := &mailbox.UserInfo{Username: "up@d.test", Home: filepath.Join(r.root, "up@d.test"), Driver: driver, Separator: "/"}
			store := ByDriver(driver, r.sc, lockstest.Server(t)()).OpenUser(info)
			if err := store.Init(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			box := mailboxbase.Open(store, file.New().OpenUser(info))
			ops := mailops.New(mailops.Config{Protocol: "jmap"}, box, info)
			if err := ops.EnsureUserKey(box); err != nil {
				t.Fatalf("EnsureUserKey: %v", err)
			}
			root := mailbox.Driver(store).(interface{ StoreRoot() string }).StoreRoot()
			v, err := CryptLayer(r.sc).ForUser(mailcrypt.FolderRef{User: info.Username, Root: root})
			if err != nil || !v.HasKey() {
				t.Fatalf("ForUser: %v, has key %v", err, err == nil && v.HasKey())
			}
		})
	}
}
