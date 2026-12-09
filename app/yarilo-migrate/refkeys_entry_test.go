package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream/refkeytest"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxref"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/internal/userdbinfo"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// mapUserdb answers each account's userdb row as the stand's query does:
// mail = <driver>:~/<root>:INDEX=~/index, or no mail location at all.
type mapUserdb map[string]string

func (m mapUserdb) Lookup(user string) (*protocol.UserInfo, error) {
	loc, ok := m[user]
	if !ok {
		return nil, nil
	}
	return &protocol.UserInfo{Username: user, MailLocation: loc}, nil
}

func spawnUserdb(t *testing.T, db protocol.Userdb) string {
	t.Helper()
	srv := protocol.NewMasterServer(db)
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.ListenAndServe(ctx, addr, nil) //nolint:errcheck
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if c, err := (&net.Dialer{Timeout: 50 * time.Millisecond}).DialContext(ctx, "tcp", addr); err == nil {
			c.Close()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return addr
}

// entryRig is a deployment like the stand's: a config file, a lock service
// it dials, a userdb it asks, homes under <root>/<domain>/<user>.
type entryRig struct {
	t       *testing.T
	root    string
	cfgPath string
	userdb  mapUserdb
}

func newEntryRig(t *testing.T, mailDriver string, userdb mapUserdb) *entryRig {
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
	root := filepath.Join(dir, "vhosts")
	cfg := fmt.Sprintf(`storage:
  mail_driver: %q
  maildir_root: %s
  mail_home: "%%d/%%n"
  mail_temp_dir: %s
  mail_crypt:
    write: age
    public_key: ""
    keys: folder
    key_type: x25519
    user_key: server
    server_public_key: %s
    server_private_keys: %s
internal_tls:
  enabled: false
backend_api:
  auth_master_addr: %s
locks_client:
  mode: embedded
  socket: %s
`, mailDriver, root, filepath.Join(dir, "tmp"), write("spub", server.Recipient().String()),
		write("spriv", server.String()), spawnUserdb(t, userdb), lockstest.ServerSocket(t))
	t.Cleanup(func() { mailboxbuild.SetKeyLocker(nil); mailboxbuild.SetMetadataDict(&config.Config{}, nil) })
	return &entryRig{t: t, root: root, cfgPath: write("yarilo.yaml", cfg), userdb: userdb}
}

func (r *entryRig) home(user string) string {
	return filepath.Join(r.root, user[strings.IndexByte(user, '@')+1:], user[:strings.IndexByte(user, '@')])
}

// info is the account as the server resolves it: its home, then its
// userdb row.
func (r *entryRig) info(user string) *mailbox.UserInfo {
	ui := &mailbox.UserInfo{Username: user, Home: r.home(user), Separator: "/"}
	if pui, _ := r.userdb.Lookup(user); pui != nil {
		userdbinfo.Apply(ui, pui, user)
	}
	return ui
}

func (r *entryRig) run(user, driver string) error {
	return runReferenceKeys(refKeysOpts{
		guidOpts:      guidOpts{ConfigPath: r.cfgPath, User: user, Driver: driver},
		AttributeDict: defaultAttributeDict,
	})
}

// read is every message of folder through the account's own driver.
func (r *entryRig) read(user, driver, folder string) []string {
	r.t.Helper()
	cfg, err := config.Load(r.cfgPath)
	if err != nil {
		r.t.Fatal(err)
	}
	ui := r.info(user)
	if ui.Driver == "" {
		ui.Driver = driver
	}
	store := mailboxbuild.ByDriver(ui.Driver, cfg.Storage, nil).OpenUser(ui)
	idx := file.New().OpenUser(ui)
	defer store.Close() //nolint:errcheck
	defer idx.Close()   //nolint:errcheck
	box := mailboxbase.Open(store, idx)
	f, err := box.Folder(folder, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	msgs, _ := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	var out []string
	for _, m := range msgs {
		rc, err := box.OpenMessage(folder, m)
		if err != nil {
			r.t.Fatalf("%s %s uid %d: %v", user, folder, m.UID, err)
		}
		b := make([]byte, 0, 2048)
		buf := make([]byte, 512)
		for {
			n, err := rc.Read(buf)
			b = append(b, buf[:n]...)
			if err != nil {
				break
			}
		}
		rc.Close() //nolint:errcheck
		out = append(out, string(b))
	}
	return out
}

// sdboxVectors puts the reference's own vectors at user's home, the mail
// under mailRoot.
func (r *entryRig) sdboxVectors(user, mailRoot string) {
	r.t.Helper()
	vec := filepath.Join("..", "..", "internal", "mailcrypt", "refimport", "testdata", "reference-keys", "home", "u-prime256v1-none")
	copyDir(r.t, filepath.Join(vec, "mail"), filepath.Join(r.home(user), mailRoot))
	attrs, err := os.ReadFile(filepath.Join(vec, defaultDictFile))
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.home(user), defaultDictFile), attrs, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// keyDict is a dict holding a user key and one folder key under guid, with
// a second folder GUID when orphan is set.
func keyDict(t *testing.T, guid string, folder *ecdh.PrivateKey, orphan bool) string {
	t.Helper()
	user, _ := ecdh.P256().GenerateKey(rand.Reader)
	line := func(g, kind, id, v string) string {
		return "priv/" + g + "/vendor/vendor.dovecot/pvt/" + kind + "privkeys/" + id + "\n" + v + "\n"
	}
	d := line(guid, "server/vendor/vendor.dovecot/pvt/crypt/", refkeytest.ID(user.PublicKey()), refkeytest.Private(user, nil, nil, false)) +
		line(guid, "crypt/", refkeytest.ID(folder.PublicKey()), refkeytest.Private(folder, nil, user.PublicKey(), false))
	if orphan {
		other, _ := ecdh.P256().GenerateKey(rand.Reader)
		d += line("ffffffffffffffffffffffffffffffff", "crypt/", refkeytest.ID(other.PublicKey()), refkeytest.Private(other, nil, user.PublicKey(), false))
	}
	return d
}

// maildirStore is a store in the reference's maildir layout with one INBOX
// message the reference sealed to a folder key.
func (r *entryRig) maildirStore(user string, orphan bool) {
	r.t.Helper()
	dir := filepath.Join("..", "..", "internal", "mailcrypt", "refstream", "testdata", "reference")
	stream, _ := os.ReadFile(filepath.Join(dir, "prime256v1-gcm-16.bin"))
	pemKey, _ := os.ReadFile(filepath.Join(dir, "prime256v1.pem"))
	folder, err := refstream.ParsePrivateKeyPEM(pemKey)
	if err != nil {
		r.t.Fatal(err)
	}
	const guid = "0123456789abcdef0123456789abcdef"
	inbox := filepath.Join(r.home(user), "Maildir")
	for _, d := range []string{"cur", "new", "tmp"} {
		os.MkdirAll(filepath.Join(inbox, d), 0o700) //nolint:errcheck
	}
	os.WriteFile(filepath.Join(inbox, "cur", "1700000000.M1P1.ref,S=16:2,"), stream, 0o600)                                      //nolint:errcheck
	os.WriteFile(filepath.Join(inbox, "dovecot-uidlist"), []byte("3 V1700000000 N2 G"+guid+"\n1 :1700000000.M1P1.ref\n"), 0o600) //nolint:errcheck
	os.WriteFile(filepath.Join(r.home(user), defaultDictFile), []byte(keyDict(r.t, guid, folder, orphan)), 0o600)                //nolint:errcheck
}

// mdboxIndex is the reference's own mdbox index of INBOX and a dict with a
// folder key under its GUID.
func (r *entryRig) mdboxIndex(user string) {
	r.t.Helper()
	leaf := filepath.Join(r.home(user), "mdbox", "mailboxes", "INBOX", "dbox-Mails")
	os.MkdirAll(leaf, 0o700)                                                          //nolint:errcheck
	os.WriteFile(filepath.Join(leaf, "dovecot.index"), dboxref.IndexBase(r.t), 0o600) //nolint:errcheck
	folder, _ := ecdh.P256().GenerateKey(rand.Reader)
	os.WriteFile(filepath.Join(r.home(user), defaultDictFile), []byte(keyDict(r.t, "f98916129422936a3d5c0000983eaf89", folder, false)), 0o600) //nolint:errcheck
}

// --reference-keys through its entry, on a config like the stand's, which
// names no mail driver: three accounts on three drivers, each opened with
// the driver its userdb names; every message reads after through that
// driver (docs-internal#403).
func TestReferenceKeysTakeEachAccountsOwnDriver(t *testing.T) {
	for _, mailDriver := range []string{"", "maildir"} {
		t.Run("mail_driver="+mailDriver, func(t *testing.T) {
			r := newEntryRig(t, mailDriver, mapUserdb{
				"s@d1.test": "sdbox:~/sdbox:INDEX=~/index",
				"m@d1.test": "maildir:~/Maildir:INDEX=~/index",
				"x@d1.test": "mdbox:~/mdbox:INDEX=~/index",
			})
			r.sdboxVectors("s@d1.test", "sdbox")
			r.maildirStore("m@d1.test", false)
			r.mdboxIndex("x@d1.test")
			for _, u := range []string{"s@d1.test", "m@d1.test", "x@d1.test"} {
				if err := r.run(u, ""); err != nil {
					t.Fatalf("%s: %v", u, err)
				}
			}
			for folder, n := range map[string]int{"INBOX": 1, "Work": 2, "Shared": 1} {
				got := r.read("s@d1.test", "", folder)
				if len(got) != n {
					t.Fatalf("sdbox %s: %d messages, want %d", folder, len(got), n)
				}
				for _, b := range got {
					if !strings.Contains(b, "vector body u-prime256v1-none "+folder+" ") {
						t.Fatalf("sdbox %s reads %q", folder, b)
					}
				}
			}
			if got := r.read("m@d1.test", "", "INBOX"); len(got) != 1 || len(got[0]) != 16 {
				t.Fatalf("maildir INBOX reads %q", got)
			}
			// mdbox: no reference mdbox store with sealed mail is in testdata;
			// the folder is found and its key lands in its key file.
			keyFiles := 0
			filepath.Walk(r.home("x@d1.test"), func(p string, fi os.FileInfo, err error) error { //nolint:errcheck
				if err == nil && fi.Name() == "yarilo-crypt-keys" {
					keyFiles++
				}
				return nil
			})
			if keyFiles != 1 {
				t.Fatalf("mdbox: %d folder key files, want 1", keyFiles)
			}
		})
	}
}

// An account whose userdb names no driver is opened with the run's: right,
// it imports; wrong, nothing maps and the run fails naming the account.
func TestReferenceKeysAccountWithNoDriverInItsUserdb(t *testing.T) {
	r := newEntryRig(t, "", mapUserdb{"n@d1.test": ""})
	r.sdboxVectors("n@d1.test", "sdbox")
	err := r.run("n@d1.test", "maildir")
	if err == nil || !strings.Contains(err.Error(), "n@d1.test") {
		t.Fatalf("the wrong driver: %v, want a failure naming the account", err)
	}
	if err := r.run("n@d1.test", "sdbox"); err != nil {
		t.Fatalf("the run's driver: %v", err)
	}
	if got := r.read("n@d1.test", "sdbox", "INBOX"); len(got) != 1 {
		t.Fatalf("INBOX reads %d", len(got))
	}
}

// A folder GUID that names no folder fails the run, though the rest of the
// account's keys are taken.
func TestReferenceKeysAnUnmappedGUIDFailsTheRun(t *testing.T) {
	r := newEntryRig(t, "", mapUserdb{"o@d1.test": "maildir:~/Maildir:INDEX=~/index"})
	r.maildirStore("o@d1.test", true)
	err := r.run("o@d1.test", "")
	if err == nil || !strings.Contains(err.Error(), "1 folder GUIDs") {
		t.Fatalf("an unmapped GUID: %v", err)
	}
	if got := r.read("o@d1.test", "", "INBOX"); len(got) != 1 {
		t.Fatalf("the mapped folder was not taken: %d", len(got))
	}
}

// The copy writes an account with the driver its userdb names, not the one
// --dst names: the server reads the account with its userdb's driver.
func TestACopyWritesTheDriverTheUserdbNames(t *testing.T) {
	r := newEntryRig(t, "", mapUserdb{importUser: "sdbox:~/sdbox:INDEX=~/index"})
	cfg, err := config.Load(r.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	locker, err := guidLocker(cfg)
	if err != nil {
		t.Fatal(err)
	}
	closeDict, err := setupCrypt(cfg, locker)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDict()
	crypt := mailboxbuild.CryptLayer(cfg.Storage)
	box, err := pickBackend("mdbox", crypt)
	if err != nil {
		t.Fatal(err)
	}
	opts := importOpts{Driver: "mdbox", Crypt: crypt, Locker: locker}
	closeUserdb, err := userDrivers(cfg, crypt, box, &opts)
	if err != nil {
		t.Fatal(err)
	}
	defer closeUserdb()
	src, dst := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(src, "example.com", "alice"), 0o700) //nolint:errcheck
	resolver := &mailbox.Resolver{Root: dst, HomeTemplate: "%d/%n"}
	w := stubWalker{msgs: []sourceMessage{{Folder: "INBOX", Body: []byte("From: a@b\r\n\r\nx\r\n")}}}
	if m, _, err := migrateUser(w, src, box, file.New(), resolver, opts, importUser); err != nil || m != 1 {
		t.Fatalf("migrated %d: %v", m, err)
	}
	var sdboxFiles, mdboxFiles int
	filepath.Walk(dst, func(p string, fi os.FileInfo, err error) error { //nolint:errcheck
		if err != nil || fi.IsDir() {
			return nil
		}
		switch {
		case strings.HasPrefix(fi.Name(), "u."):
			sdboxFiles++
		case strings.HasPrefix(fi.Name(), "m."):
			mdboxFiles++
		}
		return nil
	})
	if sdboxFiles != 1 || mdboxFiles != 0 {
		t.Fatalf("sdbox message files %d, mdbox storage files %d: want the account's sdbox", sdboxFiles, mdboxFiles)
	}
}

// An account with folder keys none of whose GUIDs names a folder of its
// store fails by name, with what it found: no key was taken.
func TestReferenceKeysAnAccountWithNothingMappedFailsByName(t *testing.T) {
	r := newEntryRig(t, "", mapUserdb{"z@d1.test": "maildir:~/Maildir:INDEX=~/index"})
	r.maildirStore("z@d1.test", false)
	uidlist := filepath.Join(r.home("z@d1.test"), "Maildir", "dovecot-uidlist")
	os.WriteFile(uidlist, []byte("3 V1700000000 N2 Geeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee\n1 :1700000000.M1P1.ref\n"), 0o600) //nolint:errcheck
	err := r.run("z@d1.test", "")
	if err == nil || !strings.Contains(err.Error(), "z@d1.test: none of the 1 folder GUIDs") {
		t.Fatalf("nothing mapped: %v", err)
	}
}
