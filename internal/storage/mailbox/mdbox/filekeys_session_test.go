package mdbox

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Under user_key: password the session that unlocks its key gets a store for
// the file keys its folder views unwrap, and loses it with the key: a ref of
// this handle carries it in between, and none before or after
// (docs-internal#398).
func TestTheSessionsFileKeysGoWithItsKey(t *testing.T) {
	l := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{
		KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 1})})
	be := New(WithCrypt(l), WithLocker(lockstest.Server(t)()))
	box := be.OpenUser(&mailbox.UserInfo{Username: "u@x", Home: t.TempDir(), Driver: "mdbox"})
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	defer box.Close() //nolint:errcheck
	u := mailbox.Driver(box).(*userMailbox)
	if u.cryptRef("INBOX").FileKeys != nil {
		t.Fatal("a store before the unlock")
	}
	release, err := u.UnlockUser([]byte("pw"), true)
	if err != nil {
		t.Fatal(err)
	}
	if ref := u.cryptRef("INBOX"); ref.FileKeys == nil || ref.Key == nil {
		t.Fatalf("after the unlock: key %v, store %v", ref.Key != nil, ref.FileKeys != nil)
	}
	release()
	if u.cryptRef("INBOX").FileKeys != nil || u.fileKeys.Load() != nil {
		t.Fatal("the store, and the file keys in it, outlived the release")
	}
}
