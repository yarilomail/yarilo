package lmtp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The reads of the folder index one delivery makes, with the quota on: one a
// folder for the quota count and one for the folder delivered to; maildir two
// more, to align its UID space with the uidlist. The quota used to read every
// folder three times, open, size and sizeless records (#2722).
func TestADeliveryReadsTheIndexOnceAFolder(t *testing.T) {
	alignReads := map[string]int{"maildir": 2}
	for _, d := range costDrivers {
		for _, extra := range []int{0, 45} {
			t.Run(fmt.Sprintf("%s/%d extra folders", d.name, extra), func(t *testing.T) {
				resolver := &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n", DefaultQuotaRules: []string{"*:storage=10G"}}
				info, err := resolver.UserInfo("alice@example.com", "")
				if err != nil {
					t.Fatal(err)
				}
				info.Driver = d.name
				fill := &session{opts: costOptions(d, resolver)}
				box := fill.opts.Mailbox.OpenUser(info)
				if err := box.Init(); err != nil {
					t.Fatal(err)
				}
				for i := range extra {
					if err := box.Create(fmt.Sprintf("F%02d", i)); err != nil {
						t.Fatal(err)
					}
				}
				ui := fill.opts.Index.OpenUser(info)
				mbox := mailboxbase.Open(box, ui)
				ops := mailops.NewDelivery(fill.mailopsConfig(), mbox, info)
				for i := range 5 {
					raw := costMessage(i)
					if _, _, _, err := deliverOne(ops, mbox, "INBOX", strings.NewReader(raw), int64(len(raw)), info.Username, "s@x", nil); err != nil {
						t.Fatal(err)
					}
				}
				box.Close() //nolint:errcheck
				ui.Close()  //nolint:errcheck

				s := &session{opts: costOptions(d, resolver), from: "s@x", rcpts: []string{info.Username},
					rcptUserInfo: map[string]*mailbox.UserInfo{info.Username: info}}
				var reads uint64
				// The first delivery of a process opens every folder; the second
				// is the steady state.
				for k := range 2 {
					raw := costMessage(100 + k)
					before := histCount(t, "fileindex_read_seconds", "")
					sink := &statusSink{}
					if err := s.LMTPData(strings.NewReader(raw), sink); err != nil {
						t.Fatal(err)
					}
					if err := sink.errs[info.Username]; err != nil {
						t.Fatalf("the delivery was refused: %v", err)
					}
					reads = histCount(t, "fileindex_read_seconds", "") - before
				}
				// After the deliveries: the first one makes the folders a delivery
				// configures.
				check := s.opts.Mailbox.OpenUser(info)
				defer check.Close() //nolint:errcheck
				entries, err := check.ListFolders()
				if err != nil {
					t.Fatal(err)
				}
				folders := len(mailbox.SelectableNames(entries))
				if folders < 1+extra {
					t.Fatalf("%d folders, want at least %d", folders, 1+extra)
				}
				want := uint64(folders + 1 + alignReads[d.name])
				if reads != want {
					t.Errorf("one delivery into %d folders read the index %d times, want %d", folders, reads, want)
				}
			})
		}
	}
}
