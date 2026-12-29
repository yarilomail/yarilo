//go:build flatcurve

package ftsservice

import (
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/yarilomail/yarilo/v2/internal/fts/flatcurve"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func labelIs(m *dto.Metric, name, value string) bool {
	for _, l := range m.GetLabel() {
		if l.GetName() == name && l.GetValue() == value {
			return true
		}
	}
	return false
}

func skippedLocked(t *testing.T) float64 {
	t.Helper()
	return gatherCounter(t, "fts_index_skipped_total", "reason", "locked")
}

func gatherCounter(t *testing.T, name, label, value string) float64 {
	t.Helper()
	mfs, _ := prometheus.DefaultGatherer.Gather()
	sum := 0.0
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelIs(m, label, value) {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

// Under user_key: password the FTS service holds no key, and no key of a
// folder sealed to a password user key opens in it: it opens none of the
// folder's bodies, counts each message once as skipped for a locked key,
// and keeps its checkpoint; once the password is cleared from the key the
// same messages are indexed (docs-internal#402). On every driver.
func TestTheIndexerOpensNoBodyOfALockedFolder(t *testing.T) {
	for _, driver := range []string{"maildir", "mdbox", "sdbox"} {
		t.Run(driver, func(t *testing.T) { testIndexerLockedFolder(t, driver) })
	}
}

func testIndexerLockedFolder(t *testing.T, driver string) {
	const n = 4
	server, _ := age.GenerateX25519Identity()
	ring := func() *mailcrypt.Layer {
		return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
			KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1,
			ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
	}
	locker := lockstest.Server(t)()
	backend := func(l *mailcrypt.Layer) mailbox.MailboxBackend {
		switch driver {
		case "mdbox":
			return mdbox.New(mdbox.WithCrypt(l), mdbox.WithLocker(locker))
		case "sdbox":
			return dboxv2.New(dboxv2.WithCrypt(l), dboxv2.WithLocker(locker))
		}
		return maildir.New(maildir.WithCrypt(l))
	}
	root := t.TempDir()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	info, _ := resolver.UserInfo(testUser, "")
	info.Driver = driver

	// The session's process: it holds the key and writes.
	writer := ring()
	box := backend(writer).OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	release, err := box.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}).UnlockUser([]byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey(testMbox.Name); err != nil {
		t.Fatal(err)
	}
	uidx := file.New().OpenUser(info)
	t.Cleanup(func() { release(); box.Close(); uidx.Close() }) //nolint:errcheck
	for i := uint32(1); i <= n; i++ {
		saveMessage(t, box, uidx, i, "sealed")
	}

	// The FTS service's process: a ring of its own, which no session fills.
	var opens atomic.Int64
	mailcrypt.HookFailuresForTest(func(op, _ string) {
		if op == "open" || op == "read" {
			opens.Add(1)
		}
	})
	defer mailcrypt.HookFailuresForTest(nil)
	set := language.DefaultSettings()
	chain, err := language.NewMultiChain([]string{set.Language}, set.Filters, nil, set.TokenMaxLen, set.AddressMaxLen, 0)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(testOpts(Options{
		Engine:  flatcurve.New(flatcurve.Options{CommitLimit: 500, MinTermSize: 2, RotateCount: 5000}),
		Mailbox: backend(ring()),
		Index:   file.New(),
		ResolveUser: func(u string) (*mailbox.UserInfo, error) {
			ui, err := resolver.UserInfo(u, "")
			ui.Driver = driver
			return ui, err
		},
		Chain:       chain,
		CommitLimit: 2,
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() }) //nolint:errcheck

	integrity0 := gatherCounter(t, "mailbox_crypt_failed_total", "reason", "integrity")
	before := skippedLocked(t)
	for pass := 0; pass < 2; pass++ {
		if err := svc.Index(testUser, testMbox, n, 0); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for skippedLocked(t)-before < n && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if d := skippedLocked(t) - before; d != n {
		t.Fatalf("%v messages counted skipped (locked) over two passes, want %d, each once", d, n)
	}
	if o := opens.Load(); o != 0 {
		t.Fatalf("the indexer tried %d bodies of a locked folder", o)
	}
	if d := gatherCounter(t, "mailbox_crypt_failed_total", "reason", "integrity") - integrity0; d != 0 {
		t.Fatalf("%v failures counted integrity", d)
	}
	if st, err := svc.Status(testUser, testMbox); err != nil || st.LastUID != 0 {
		t.Fatalf("checkpoint %d (%v): it moved past messages it could not read", st.LastUID, err)
	}

	// The password cleared from the key: the same messages are indexed.
	ref := box.(interface {
		CryptRef(string) mailcrypt.FolderRef
	}).CryptRef(testMbox.Name)
	if err := writer.ChangeUserPassword(ref, []byte("pw"), nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.Index(testUser, testMbox, n, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st, _ := svc.Status(testUser, testMbox); st.LastUID == n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, err := svc.Status(testUser, testMbox)
	last := st.LastUID
	t.Fatalf("after the password was cleared the checkpoint is %d (%v), want %d", last, err, n)
}
