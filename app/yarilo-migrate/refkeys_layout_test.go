package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream/refkeytest"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxref"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// defaultDictFile is the attribute dict's file in the home, as
// --reference-attribute-dict names it by default.
var defaultDictFile = strings.TrimPrefix(defaultAttributeDict, "file:%h/")

// layoutRig is one account as the stand's server sees it: its home under the
// maildir root, its mail root the home's <driver> directory (the row's
// maildir column), keys: folder under user_key: server.
type layoutRig struct {
	t        *testing.T
	sc       config.StorageConfig
	info     *mailbox.UserInfo
	mailRoot string
}

func newLayoutRig(t *testing.T, driver string) *layoutRig {
	t.Helper()
	dir := t.TempDir()
	server, _ := age.GenerateX25519Identity()
	write := func(name, data string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(data+"\n"), 0o600) //nolint:errcheck
		return p
	}
	cfg := config.Defaults()
	sc := cfg.Storage
	sc.MailCrypt.Write, sc.MailCrypt.PublicKey, sc.MailCrypt.PrivateKeys = "age", "", ""
	sc.MailCrypt.Keys, sc.MailCrypt.KeyType, sc.MailCrypt.UserKey = "folder", keyfile.X25519, "server"
	sc.MailCrypt.ServerPublicKey = write("spub", server.Recipient().String())
	sc.MailCrypt.ServerPrivateKeys = write("spriv", server.String())
	sc.MailTempDir = filepath.Join(dir, "tmp")
	sc.MaildirRoot = filepath.Join(dir, "vhosts")
	cfg.Storage = sc
	locker := lockstest.Server(t)()
	_, closeDict, err := setupCrypt(cfg, locker)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeDict(); mailboxbuild.SetKeyLocker(nil) })
	home := filepath.Join(sc.MaildirRoot, "d00003.test", importUser)
	// The mail root is the home's <driver> directory, as the driver lays it
	// out for an account whose userdb names no mail path.
	info := &mailbox.UserInfo{Username: importUser, Home: home, Driver: driver, Separator: "/"}
	// The directory is the driver's own, as the stand's rows name it; maildir
	// spells it with a capital (a case-blind disk hides the difference).
	root := map[string]string{"maildir": "Maildir", "sdbox": "sdbox", "mdbox": "mdbox"}[driver]
	return &layoutRig{t: t, sc: sc, info: info, mailRoot: filepath.Join(home, root)}
}

func (r *layoutRig) store() mailbox.UserMailbox {
	return mailboxbuild.ByDriver(r.info.Driver, r.sc, nil).OpenUser(r.info)
}

// importKeys runs the --reference-keys import of the account, as the server
// would find its folders.
func (r *layoutRig) importKeys() refKeysStats {
	r.t.Helper()
	ring := mailboxbuild.CryptLayer(r.sc).KeyRing()
	var st refKeysStats
	idx := file.New().OpenUser(r.info)
	defer idx.Close() //nolint:errcheck
	if err := importUserKeys(ring, r.store(), idx, r.info, r.info.Driver, refKeysOpts{AttributeDict: defaultAttributeDict}, &st); err != nil {
		r.t.Fatal(err)
	}
	return st
}

// read is every message of folder as the driver opens it.
func (r *layoutRig) read(folder string) []string {
	r.t.Helper()
	store := r.store()
	idx := file.New().OpenUser(r.info)
	defer store.Close() //nolint:errcheck
	defer idx.Close()   //nolint:errcheck
	box := mailboxbase.Open(store, idx)
	f, err := box.Folder(folder, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		r.t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		rc, err := box.OpenMessage(folder, m)
		if err != nil {
			r.t.Fatalf("%s uid %d: %v", folder, m.UID, err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		out = append(out, string(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))))
	}
	return out
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if fi.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// sdbox: the reference's own vectors, put where the server keeps the
// account's mail; each folder is found by its GUID and every message reads
// through the driver as it was handed to the reference.
func TestReferenceKeysInTheServersSdboxLayout(t *testing.T) {
	r := newLayoutRig(t, "sdbox")
	vec := filepath.Join("..", "..", "internal", "mailcrypt", "refimport", "testdata", "reference-keys")
	user := "u-prime256v1-none"
	copyDir(t, filepath.Join(vec, "home", user, "mail"), r.mailRoot)
	attrs, err := os.ReadFile(filepath.Join(vec, "home", user, defaultDictFile))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.info.Home, defaultDictFile), attrs, 0o600) //nolint:errcheck

	st := r.importKeys()
	if st.FolderKeys != 4 || st.Unmapped != 0 || st.UserKeys != 1 {
		t.Fatalf("import %+v", st)
	}
	for folder, n := range map[string]int{"INBOX": 1, "Work": 2, "Shared": 1} {
		got := r.read(folder)
		if len(got) != n {
			t.Fatalf("%s: %d messages, want %d", folder, len(got), n)
		}
		for _, body := range got {
			if !strings.Contains(body, "vector body "+user+" "+folder+" ") {
				t.Fatalf("%s reads %q", folder, body)
			}
		}
	}
}

// maildir: a store in the reference's maildir layout, its folder GUID in the
// uidlist the driver takes up, its INBOX message sealed by the reference to a
// folder key.
func TestReferenceKeysInTheServersMaildirLayout(t *testing.T) {
	r := newLayoutRig(t, "maildir")
	dir := filepath.Join("..", "..", "internal", "mailcrypt", "refstream", "testdata", "reference")
	stream, _ := os.ReadFile(filepath.Join(dir, "prime256v1-gcm-16.bin"))
	pemKey, _ := os.ReadFile(filepath.Join(dir, "prime256v1.pem"))
	folder, err := refstream.ParsePrivateKeyPEM(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	user, _ := ecdh.P256().GenerateKey(rand.Reader)
	const guid = "0123456789abcdef0123456789abcdef"
	inbox := r.mailRoot
	for _, d := range []string{"cur", "new", "tmp"} {
		os.MkdirAll(filepath.Join(inbox, d), 0o700) //nolint:errcheck
	}
	os.WriteFile(filepath.Join(inbox, "cur", "1700000000.M1P1.ref,S=16:2,"), stream, 0o600)                                      //nolint:errcheck
	os.WriteFile(filepath.Join(inbox, "dovecot-uidlist"), []byte("3 V1700000000 N2 G"+guid+"\n1 :1700000000.M1P1.ref\n"), 0o600) //nolint:errcheck
	dict := "priv/" + guid + "/vendor/vendor.dovecot/pvt/server/vendor/vendor.dovecot/pvt/crypt/privkeys/" + refkeytest.ID(user.PublicKey()) + "\n" +
		refkeytest.Private(user, nil, nil, false) + "\n" +
		"priv/" + guid + "/vendor/vendor.dovecot/pvt/crypt/privkeys/" + refkeytest.ID(folder.PublicKey()) + "\n" +
		refkeytest.Private(folder, nil, user.PublicKey(), false) + "\n"
	os.WriteFile(filepath.Join(r.info.Home, defaultDictFile), []byte(dict), 0o600) //nolint:errcheck

	st := r.importKeys()
	if st.FolderKeys != 1 || st.Unmapped != 0 {
		t.Fatalf("import %+v", st)
	}
	if got := r.read("INBOX"); len(got) != 1 || len(got[0]) != 16 {
		t.Fatalf("INBOX reads %q", got)
	}
}

// mdbox: the reference's own index of an mdbox folder, found where the
// server's index finds a foreign folder; the folder's key lands in its key
// file.
func TestReferenceKeysFindTheServersMdboxFolder(t *testing.T) {
	r := newLayoutRig(t, "mdbox")
	leaf := filepath.Join(r.mailRoot, "mailboxes", "INBOX", "dbox-Mails")
	os.MkdirAll(leaf, 0o700)                                                        //nolint:errcheck
	os.WriteFile(filepath.Join(leaf, "dovecot.index"), dboxref.IndexBase(t), 0o600) //nolint:errcheck
	const guid = "f98916129422936a3d5c0000983eaf89"
	user, _ := ecdh.P256().GenerateKey(rand.Reader)
	folder, _ := ecdh.P256().GenerateKey(rand.Reader)
	dict := "priv/" + guid + "/vendor/vendor.dovecot/pvt/server/vendor/vendor.dovecot/pvt/crypt/privkeys/" + refkeytest.ID(user.PublicKey()) + "\n" +
		refkeytest.Private(user, nil, nil, false) + "\n" +
		"priv/" + guid + "/vendor/vendor.dovecot/pvt/crypt/privkeys/" + refkeytest.ID(folder.PublicKey()) + "\n" +
		refkeytest.Private(folder, nil, user.PublicKey(), false) + "\n"
	os.WriteFile(filepath.Join(r.info.Home, defaultDictFile), []byte(dict), 0o600) //nolint:errcheck
	if st := r.importKeys(); st.FolderKeys != 1 || st.Unmapped != 0 {
		t.Fatalf("import %+v", st)
	}
}
