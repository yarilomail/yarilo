package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The migrator opens dicts.metadata as the backend does, so one config gives
// one answer: with a fit dict the user key of user_key: none is kept there,
// with an unfit one (on the mail volume) no key is, in either process
// (MAILCRYPT §14.13, reviewer 2026-12-09, from #2858).
func TestTheMigratorOpensTheMetadataDictAsTheBackendDoes(t *testing.T) {
	for _, c := range []struct {
		name string
		fit  bool
	}{{"fit", true}, {"unfit", false}} {
		t.Run(c.name, func(t *testing.T) {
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
			sc.MailCrypt.Keys, sc.MailCrypt.KeyType, sc.MailCrypt.UserKey = "folder", keyfile.X25519, "none"
			sc.MailCrypt.ServerPublicKey = write("spub", server.Recipient().String())
			sc.MailCrypt.ServerPrivateKeys = write("spriv", server.String())
			sc.MailTempDir = filepath.Join(dir, "tmp")
			sc.MaildirRoot = filepath.Join(dir, "mail")
			cfg.Storage = sc
			dictPath := filepath.Join(dir, "keys", "metadata.dict")
			if !c.fit {
				dictPath = filepath.Join(sc.MaildirRoot, "metadata.dict")
			}
			os.MkdirAll(filepath.Dir(dictPath), 0o700) //nolint:errcheck
			cfg.Dicts = map[string]config.DictConfig{"metadata": {Driver: "file", Settings: map[string]any{"path": dictPath}}}
			t.Cleanup(func() { mailboxbuild.SetMetadataDict(&config.Config{}, nil) })

			answer := func(user string) string {
				ring := mailboxbuild.CryptLayer(cfg.Storage).KeyRing()
				root := filepath.Join(sc.MaildirRoot, user)
				os.MkdirAll(root, 0o700) //nolint:errcheck
				ref := mailcrypt.FolderRef{User: user, Root: root}
				err := ring.EnsureUserKey(ref)
				info, _ := ring.UserKey(ref)
				return fmt.Sprintf("made=%v protection=%q", err == nil, info.Protection)
			}

			// The backend: the dict opened and handed over at start.
			d, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": dictPath}})
			if err != nil {
				t.Fatal(err)
			}
			mailboxbuild.SetMetadataDict(cfg, d)
			backend := answer("b@x")
			_ = d.Close()
			mailboxbuild.SetMetadataDict(&config.Config{}, nil)

			// The migrator.
			_, closeDict, err := setupCrypt(cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeDict()
			migrator := answer("m@x")

			want := `made=true protection="none"`
			if !c.fit {
				want = `made=false protection=""`
			}
			if backend != want || migrator != backend {
				t.Fatalf("backend %s, migrator %s, want both %s", backend, migrator, want)
			}
		})
	}
}

// Under keys: folder the copy makes each folder's key under the owner's lock
// before its first save: the save into a keyless folder was refused, and
// the migration stopped (§14.13).
func TestACopyUnderFolderKeysMakesEachFoldersKey(t *testing.T) {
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
	cfg.Storage = sc
	_, closeDict, err := setupCrypt(cfg, lockstest.Server(t)())
	if err != nil {
		t.Fatal(err)
	}
	defer closeDict()
	t.Cleanup(func() { mailboxbuild.SetKeyLocker(nil) })
	crypt := mailboxbuild.CryptLayer(cfg.Storage)
	box, err := pickBackend("mdbox", crypt)
	if err != nil {
		t.Fatal(err)
	}
	src, dst := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(src, "example.com", "alice"), 0o700) //nolint:errcheck
	resolver := &mailbox.Resolver{Root: dst, HomeTemplate: "%d/%n"}
	w := stubWalker{msgs: []sourceMessage{
		{Folder: "INBOX", Body: []byte("From: a@b\r\n\r\n1\r\n")},
		{Folder: "Work", Body: []byte("From: a@b\r\n\r\n2\r\n")},
	}}
	m, _, err := migrateUser(w, src, box, file.New(), resolver, importOpts{Driver: "mdbox", Crypt: crypt}, importUser)
	if err != nil || m != 2 {
		t.Fatalf("migrated %d: %v", m, err)
	}
	if n := sealedFilesUnder(dst); n == 0 {
		t.Fatal("nothing sealed")
	}
	var keyFiles int
	_ = filepath.WalkDir(dst, func(p string, e fs.DirEntry, err error) error {
		if err == nil && e.Name() == keyfile.FolderFile {
			keyFiles++
		}
		return nil
	})
	if keyFiles != 2 {
		t.Fatalf("%d folder key files, want 2", keyFiles)
	}
}

// --reference-keys on a store served in place: each folder's GUID, read from
// the reference's uidlist, finds that folder's keys in the attribute dict,
// and they land in the folder's key file, marked; a GUID no folder names is
// counted, not written anywhere.
func TestReferenceKeysLandInTheFolderTheirGUIDNames(t *testing.T) {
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
	sc.MaildirRoot = filepath.Join(dir, "mail")
	cfg.Storage = sc
	locker := lockstest.Server(t)()
	_, closeDict, err := setupCrypt(cfg, locker)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDict()
	t.Cleanup(func() { mailboxbuild.SetKeyLocker(nil) })
	ring := mailboxbuild.CryptLayer(cfg.Storage).KeyRing()

	src, _ := sourceWithFolderKeys(t, nil)
	srcHome := filepath.Join(src, "example.com", "alice")
	attrs, _ := os.ReadFile(filepath.Join(srcHome, "dovecot-attributes"))
	home := filepath.Join(sc.MaildirRoot, "alice")
	info := &mailbox.UserInfo{Username: importUser, Home: home, Driver: "maildir", Separator: "/"}
	box := mailboxbuild.ByDriver("maildir", cfg.Storage, locker).OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	inboxDir := mailbox.Driver(box).(cryptRefs).CryptRef("INBOX").Dir
	os.MkdirAll(inboxDir, 0o700) //nolint:errcheck
	// The reference's uidlist names INBOX's GUID; the dict holds keys under it
	// and under one GUID no folder has.
	os.WriteFile(filepath.Join(inboxDir, "dovecot-uidlist"), []byte("3 V1 N1 G"+testInboxGUID+"\n"), 0o600) //nolint:errcheck
	orphan := strings.Replace(string(attrs), "priv/"+testInboxGUID+"/vendor/vendor.dovecot/pvt/crypt/", "priv/ffffffffffffffffffffffffffffffff/vendor/vendor.dovecot/pvt/crypt/", 1)
	os.WriteFile(filepath.Join(home, "dovecot-attributes"), []byte(string(attrs)+orphan), 0o600) //nolint:errcheck

	var st refKeysStats
	o := refKeysOpts{AttributeDict: defaultAttributeDict}
	if err := importUserKeys(ring, mailboxbuild.ByDriver("maildir", cfg.Storage, locker).OpenUser(info), file.New().OpenUser(info), info, "maildir", o, &st); err != nil {
		t.Fatal(err)
	}
	if st.FolderKeys != 1 || st.UserKeys != 1 || st.Unmapped != 1 {
		t.Fatalf("stats %+v", st)
	}
	f, err := keyfile.ReadFolder(inboxDir)
	if err != nil || f == nil || len(f.Keys) != 1 || !f.Keys[0].IsReference() {
		t.Fatalf("INBOX's key file: %+v %v", f, err)
	}
}
