package integration_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	indexfile "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func lockedFills(t *testing.T) float64 {
	t.Helper()
	mfs, _ := prometheus.DefaultGatherer.Gather()
	for _, mf := range mfs {
		if mf.GetName() != "mailbox_crypt_locked_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "path" && l.GetValue() == "fill" {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// Under user_key: password a fill outside a session cannot read a sealed body
// for its size: the record stays sizeless, and the skip is counted
// (MAILCRYPT §14.4).
func TestASizelessFillUnderALockedKeySkipsAndCounts(t *testing.T) {
	layer := func() *mailcrypt.Layer {
		return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
			KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1})})
	}
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: "u1@example.com", Home: home, Driver: "maildir"}

	// The session's process seals a body; its name carries no size.
	writer := layer()
	wbox := maildir.New(maildir.WithCrypt(writer)).OpenUser(info)
	if err := wbox.Init(); err != nil {
		t.Fatal(err)
	}
	release, err := wbox.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}).UnlockUser([]byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := wbox.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey("INBOX"); err != nil {
		t.Fatal(err)
	}
	ref := mailcrypt.FolderRef{User: info.Username, Root: wbox.(interface{ StoreRoot() string }).StoreRoot(),
		Dir: wbox.(interface{ CryptFolderDir(string) string }).CryptFolderDir("INBOX")}
	view, err := writer.For(ref)
	if err != nil {
		t.Fatal(err)
	}
	var sealed bytes.Buffer
	if err := view.Seal(&sealed, strings.NewReader("From: a@b\r\n\r\nbody\r\n")); err != nil {
		t.Fatal(err)
	}
	name := "1700000001.M1P1_1.host:2,"
	if err := os.WriteFile(filepath.Join(home, "Maildir", "cur", name), sealed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	wbox.Close() //nolint:errcheck

	// A process with no session for the user fills sizes.
	box := maildir.New(maildir.WithCrypt(layer())).OpenUser(info)
	t.Cleanup(func() { box.Close() }) //nolint:errcheck
	idx := indexfile.New().OpenUser(info)
	t.Cleanup(func() { idx.Close() }) //nolint:errcheck
	f, err := idx.OpenFolder("INBOX", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := idx.AppendMessage(f.ID, &mailbox.MessageMeta{UID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := mailbox.Driver(box).(mailbox.UIDNamer).AssignUID("INBOX", name, 1); err != nil {
		t.Fatal(err)
	}

	before := lockedFills(t)
	n, err := mailboxbase.FillSizelessRecords(idx, box, f)
	if err != nil || n != 0 {
		t.Fatalf("filled %d (%v) under a locked key", n, err)
	}
	if d := lockedFills(t) - before; d != 1 {
		t.Fatalf("%v locked fills counted, want 1", d)
	}
}
