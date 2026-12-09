package mailboxbuild

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Under user_key: password the paths of delivery and of a session open no
// body they cannot: delivery seals without opening, and the session that
// logged in reads, copies and searches with its own key. Every failure the
// crypt layer counts is recorded with its caller; none is expected, so the
// FTS indexer is the one place that met sealed mail without a key
// (docs-internal#402), and it no longer opens it.
func TestPasswordPathsOpenNothingWithoutTheKey(t *testing.T) {
	for _, driver := range []string{"maildir", "mdbox", "sdbox"} {
		t.Run(driver, func(t *testing.T) { testPasswordPaths(t, driver) })
	}
}

func testPasswordPaths(t *testing.T, driver string) {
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
	sc.MailCrypt.Keys, sc.MailCrypt.KeyType, sc.MailCrypt.UserKey = "folder", keyfile.X25519, "password"
	sc.MailCrypt.ServerPublicKey = write("spub", server.Recipient().String())
	sc.MailCrypt.ServerPrivateKeys = write("spriv", server.String())
	sc.MailCrypt.PasswordDerivations = 1
	sc.MailTempDir = filepath.Join(dir, "tmp")
	sc.MaildirRoot = filepath.Join(dir, "mail")
	locker := lockstest.Server(t)()
	SetKeyLocker(locker)
	// No METADATA dict, as a process without one: it holds no user key.
	cfg.Storage = sc
	SetMetadataDict(cfg, nil)
	readersMu.Lock()
	savedReaders := readersACL
	readersMu.Unlock()
	if err := SetShareReaders(config.ACLConfig{}, func(u string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		SetKeyLocker(nil)
		SetMetadataDict(&config.Config{}, nil)
		readersMu.Lock()
		readersACL = savedReaders
		readersMu.Unlock()
	})

	var mu sync.Mutex
	var failures []string
	mailcrypt.HookFailuresForTest(func(op, reason string) {
		pc := make([]uintptr, 24)
		n := runtime.Callers(3, pc)
		fr := runtime.CallersFrames(pc[:n])
		var at []string
		for {
			f, more := fr.Next()
			if strings.Contains(f.Function, "yarilo/v2/") {
				at = append(at, f.Function[strings.LastIndex(f.Function, "/")+1:])
			}
			if !more {
				break
			}
		}
		mu.Lock()
		failures = append(failures, op+"/"+reason+" <- "+strings.Join(at, " <- "))
		mu.Unlock()
	})
	defer mailcrypt.HookFailuresForTest(nil)

	const user = "u@x.test"
	info := &mailbox.UserInfo{Username: user, Home: filepath.Join(sc.MaildirRoot, user), Driver: driver, Separator: "/"}
	open := func() (*mailboxbase.Box, func()) {
		store := ByDriver(driver, sc, locker).OpenUser(info)
		if err := store.Init(); err != nil {
			t.Fatal(err)
		}
		idx := file.New().OpenUser(info)
		return mailboxbase.Open(store, idx), func() { store.Close(); idx.Close() } //nolint:errcheck
	}

	// The first login makes the key; delivery then seals with no session.
	sess, closeSess := open()
	defer closeSess()
	o := mailops.New(mailops.Config{Protocol: "imap", Locker: locker}, sess, info)
	release, err := o.UnlockUserKey(sess, []byte("pw"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := o.CreateFolder(sess, "Work", "Work"); err != nil {
		t.Fatal(err)
	}
	lmtp, closeLMTP := open()
	defer closeLMTP()
	d := mailops.NewDelivery(mailops.Config{Protocol: "lmtp", Locker: locker}, lmtp, info)
	bodies := []string{"Subject: one\r\n\r\nneedle one\r\n", "Subject: two\r\n\r\nneedle two\r\n"}
	for _, b := range bodies {
		if _, err := d.Save(lmtp, "INBOX", nil, mailops.SaveRequest{Body: strings.NewReader(b), Size: int64(len(b))}); err != nil {
			t.Fatalf("delivery: %v", err)
		}
	}

	// The session reads every message (a SEARCH BODY without FTS reads each)
	// and copies each to Work.
	f, err := sess.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := sess.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(msgs) != len(bodies) {
		t.Fatalf("%d messages (%v)", len(msgs), err)
	}
	found := 0
	for _, m := range msgs {
		rc, err := sess.OpenMessage("INBOX", m)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		plain, _ := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		if strings.Contains(string(plain), "needle") {
			found++
		}
		if _, err := o.SealedCopy(sess, "INBOX", m, plain, sess, "Work"); err != nil {
			t.Fatalf("copy: %v", err)
		}
		if _, err := o.Save(sess, "Work", nil, mailops.SaveRequest{Body: strings.NewReader(string(plain)), Size: int64(len(plain))}); err != nil {
			t.Fatalf("copy save: %v", err)
		}
	}
	if found != len(bodies) {
		t.Fatalf("the session's search found %d of %d", found, len(bodies))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(failures) != 0 {
		t.Fatalf("bodies opened without the key:\n%s", strings.Join(failures, "\n"))
	}
}
