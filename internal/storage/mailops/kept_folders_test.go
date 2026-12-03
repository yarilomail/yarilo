package mailops

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/storage/folderstamp"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// The delivery's quota check reaches the kept folder list through the chain a
// delivery opens: the validating store under the base box (#2773). A wrapper
// that did not pass it on would walk every time, and nothing else would say.
func TestTheDeliveryQuotaCheckUsesTheKeptList(t *testing.T) {
	folderstamp.SetKeep(folderstamp.Keep{Age: time.Minute, Users: 8})
	t.Cleanup(func() { folderstamp.SetKeep(folderstamp.Keep{}) })
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: "maildir",
		QuotaRules: []string{"*:storage=1G"}}
	store := mailbox.Validating(maildir.New(), mailbox.NameRules{}).OpenUser(info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	box := mailboxbase.Open(store, file.New().OpenUser(info))
	before := testutil.ToFloat64(folderstamp.MetricKept())
	for i := range 3 {
		o := NewDelivery(Config{Protocol: "lmtp", Quota: QuotaConfig{Engine: true, Policy: quota.Policy{StoragePercentage: 100, MessagePercentage: 100}}}, box, info)
		if err := o.Quota.CheckSave("INBOX", 10); err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
		body := "Subject: s\r\n\r\nb\r\n"
		if _, err := o.Save(box, "INBOX", nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
	}
	if got := testutil.ToFloat64(folderstamp.MetricKept()) - before; got < 2 {
		t.Fatalf("%v of three delivery checks answered from the kept list, want the last two", got)
	}
}
