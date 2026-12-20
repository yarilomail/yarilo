package lmtp

import (
	"strings"
	"testing"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
)

// readsOfOneDelivery fills a maildir folder to n and makes one more delivery
// through the path LMTP takes, returning the index records it read and the
// list maps it copied.
func readsOfOneDelivery(t *testing.T, n int) (records, copies int64) {
	t.Helper()
	f := newCostFolder(t, costDrivers[0])
	if err := f.fillTo(n); err != nil {
		t.Fatal(err)
	}
	s := &session{opts: costOptions(f.d, f.resolver)}
	box := s.opts.Mailbox.OpenUser(f.info)
	defer box.Close() //nolint:errcheck
	ui := s.opts.Index.OpenUser(f.info)
	defer ui.Close() //nolint:errcheck
	mbox := mailboxbase.Open(box, ui)
	ops := mailops.NewDelivery(s.mailopsConfig(), mbox, f.info)
	// One delivery to settle what opening the folder costs, then the one
	// measured: its reconcile takes in the delivery before it from new/.
	for i := 0; i < 2; i++ {
		r0, c0 := fileindex.RecordsRead(), maildir.ListMapCopies()
		raw := costMessage(n + i)
		if _, _, _, err := deliverOne(ops, mbox, "INBOX", strings.NewReader(raw), int64(len(raw)), f.info.Username, "s@x", nil); err != nil {
			t.Fatal(err)
		}
		records, copies = fileindex.RecordsRead()-r0, maildir.ListMapCopies()-c0
	}
	return records, copies
}

// A delivery into a maildir folder reads the same index records whatever the
// folder holds: the arrivals it takes in, not every message (#2941). And it
// copies no list map, which a lookup that lent the map made every row do.
func TestADeliveryReadsWhatItTakesInNotTheFolder(t *testing.T) {
	if testing.Short() {
		t.Skip("fills two folders")
	}
	smallR, smallC := readsOfOneDelivery(t, 200)
	largeR, largeC := readsOfOneDelivery(t, 2000)
	t.Logf("records read by one delivery: %d at 200, %d at 2000; list map copies: %d, %d", smallR, largeR, smallC, largeC)
	if smallR != largeR {
		t.Errorf("one delivery read %d index records at 200 messages and %d at 2,000: it reads the folder", smallR, largeR)
	}
	if smallR > 4 {
		t.Errorf("one delivery read %d index records, want the arrival it takes in", smallR)
	}
	if smallC != 0 || largeC != 0 {
		t.Errorf("one delivery copied the list map %d and %d times, want 0", smallC, largeC)
	}
}
