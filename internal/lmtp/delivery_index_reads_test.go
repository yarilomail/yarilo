package lmtp

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/foldercounts"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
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
				// The count reads every folder without a row in the account's
				// summary (#2812): here the ones the deliveries wrote are taken
				// from it.
				rows := 0
				if r, ok := check.(interface{ StoreRoot() string }); ok {
					rows = len(foldercounts.Read(r.StoreRoot()))
				}
				if rows < 1 {
					t.Fatalf("the deliveries wrote no count summary row")
				}
				want := uint64(folders - rows + 1 + alignReads[d.name])
				if reads != want {
					t.Errorf("one delivery into %d folders, %d of them in the summary, read the index %d times, want %d", folders, rows, reads, want)
				}
			})
		}
	}
}

// With the recipient's index kept between deliveries, a delivery after the
// first opens no folder from disk: the quota count finds them open (#2766).
func TestASecondDeliveryOpensNoFolderFromDisk(t *testing.T) {
	for _, d := range costDrivers {
		t.Run(d.name, func(t *testing.T) {
			resolver := &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n", DefaultQuotaRules: []string{"*:storage=10G"}}
			info, err := resolver.UserInfo("alice@example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			info.Driver = d.name
			opts := costOptions(d, resolver)
			opts.Index = fileindex.New(fileindex.WithFsync(mailbox.FsyncNever),
				fileindex.WithKeepIdle(fileindex.KeepIdle{Timeout: time.Minute, Users: 16, Folders: 256}))
			s := &session{opts: opts, from: "s@x", rcpts: []string{info.Username},
				rcptUserInfo: map[string]*mailbox.UserInfo{info.Username: info}}
			var opened float64
			for k := range 3 {
				raw := costMessage(200 + k)
				before := counterValue(t, "fileindex_folder_opened_from_disk_total")
				sink := &statusSink{}
				if err := s.LMTPData(strings.NewReader(raw), sink); err != nil {
					t.Fatal(err)
				}
				if err := sink.errs[info.Username]; err != nil {
					t.Fatalf("the delivery was refused: %v", err)
				}
				opened = counterValue(t, "fileindex_folder_opened_from_disk_total") - before
				if k == 0 && opened == 0 {
					t.Fatal("the first delivery opened no folder from disk: the counter does not count")
				}
			}
			if opened != 0 {
				t.Errorf("the third delivery opened %v folders from disk, want 0", opened)
			}
		})
	}
}
