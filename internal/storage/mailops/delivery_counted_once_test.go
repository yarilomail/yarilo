package mailops

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// A delivery counts its usage once, at its first check: the check of a later
// save, the fallback's after a refused plan, uses that count and does not walk
// the folders again. A message written between the two is not seen by the
// second, which a recount would.
func TestADeliveryCountsItsUsageOnce(t *testing.T) {
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir",
		QuotaRules: []string{"*:storage=1K"}}
	store := maildir.New().OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	o := NewDelivery(Config{Protocol: "lmtp", Quota: QuotaConfig{Engine: true,
		Policy: quota.Policy{StoragePercentage: 100, MessagePercentage: 100}}}, box, info)
	if err := o.Quota.CheckPlanned("INBOX", 100); err != nil {
		t.Fatalf("first check: %v", err)
	}
	o.Quota.ClearPending()
	body := "Subject: s\r\n\r\n" + strings.Repeat("b", 940)
	if _, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	if err := o.Quota.CheckPlanned("INBOX", 100); err != nil {
		t.Fatalf("the save's check counted the folders again: %v", err)
	}
}
