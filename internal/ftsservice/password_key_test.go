//go:build flatcurve

package ftsservice

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/yarilomail/yarilo/v2/internal/fts/flatcurve"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func lockedFTS(t *testing.T) float64 {
	t.Helper()
	mfs, _ := prometheus.DefaultGatherer.Gather()
	for _, mf := range mfs {
		if mf.GetName() != "mailbox_crypt_locked_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			if labelIs(m, "path", "fts") {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func labelIs(m *dto.Metric, name, value string) bool {
	for _, l := range m.GetLabel() {
		if l.GetName() == name && l.GetValue() == value {
			return true
		}
	}
	return false
}

// Under user_key: password the FTS service holds no key: a message sealed to
// it is not a hole. The run stops before it, the checkpoint stays below it,
// and it is counted (MAILCRYPT §14.4).
func TestTheIndexerStopsBeforeALockedMessage(t *testing.T) {
	ring := func() *mailcrypt.Layer {
		return mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
			KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1})})
	}
	root := t.TempDir()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	info, _ := resolver.UserInfo(testUser, "")

	// The session's process: it holds the key and writes.
	writer := maildir.New(maildir.WithCrypt(ring()))
	box := writer.OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	release, err := box.(interface {
		UnlockUser([]byte, bool) (func(), error)
	}).UnlockUser([]byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := box.(interface{ EnsureFolderKey(string) error }).EnsureFolderKey(testMbox.Name); err != nil {
		t.Fatal(err)
	}
	uidx := file.New().OpenUser(info)
	t.Cleanup(func() { box.Close(); uidx.Close() }) //nolint:errcheck
	saveMessage(t, box, uidx, 1, "sealed")

	// The FTS service's process: a ring of its own, which no session fills.
	set := language.DefaultSettings()
	chain, err := language.NewMultiChain([]string{set.Language}, set.Filters, nil, set.TokenMaxLen, set.AddressMaxLen, 0)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(testOpts(Options{
		Engine:      flatcurve.New(flatcurve.Options{CommitLimit: 500, MinTermSize: 2, RotateCount: 5000}),
		Mailbox:     maildir.New(maildir.WithCrypt(ring())),
		Index:       file.New(),
		ResolveUser: func(u string) (*mailbox.UserInfo, error) { return resolver.UserInfo(u, "") },
		Chain:       chain,
		CommitLimit: 2,
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() }) //nolint:errcheck

	before := lockedFTS(t)
	if err := svc.Index(testUser, testMbox, 1, 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for lockedFTS(t) == before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if lockedFTS(t) == before {
		t.Fatal("the locked message was not counted")
	}
	time.Sleep(100 * time.Millisecond)
	if last, _, err := svc.Status(testUser, testMbox); err != nil || last != 0 {
		t.Fatalf("checkpoint %d (%v): the indexer went past a message it could not read", last, err)
	}
}
