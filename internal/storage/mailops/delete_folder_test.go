package mailops

import (
	"fmt"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// plainRig is one driver without encryption, with a real lock service.
func plainRig(t *testing.T, d keyedDriver) *keyedRig {
	return &keyedRig{dial: lockstest.Server(t), drv: d}
}

// fillFolder saves n messages into folder, the way a client's APPEND and
// COPY do.
func fillFolder(t *testing.T, box mailbox.Box, o *Ops, folder string, n int) {
	t.Helper()
	for i := range n {
		body := fmt.Sprintf("Subject: %d\r\n\r\n%s\r\n", i, strings.Repeat("x", 200))
		if _, err := o.Save(box, folder, nil, SaveRequest{Body: strings.NewReader(body), Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
	}
}

// Deleting a folder in mdbox releases its messages' records, so the next
// purge drops them: before, the folder's directory went and the records
// stayed referenced in the map for good (#2838).
func TestDeletingAFolderReleasesItsMdboxRecords(t *testing.T) {
	d := keyedDrivers[2]
	if d.name != "mdbox" {
		t.Fatalf("driver %s, want mdbox", d.name)
	}
	r := plainRig(t, d)
	box, o := r.open(t, "alice@example.com")
	if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	fillFolder(t, box, o, "Gone", 3)
	fillFolder(t, box, o, "INBOX", 1)
	if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
		t.Fatal(err)
	}
	stats, err := mailbox.Driver(box.Store()).(interface {
		Purge() (mdbox.PurgeStats, error)
	}).Purge()
	if err != nil {
		t.Fatal(err)
	}
	if stats.RecordsExpunged != 3 || stats.RecordsKept != 1 {
		t.Fatalf("purge after deleting a folder of 3: %+v, want 3 dropped and INBOX's 1 kept", stats)
	}
}

// Deleting a non-empty folder moves the quota usage as removing its messages
// does, on every driver: the usage a session holds drops at once (#2838).
func TestDeletingAFolderMovesTheQuota(t *testing.T) {
	for _, d := range keyedDrivers {
		t.Run(d.name, func(t *testing.T) {
			r := plainRig(t, d)
			box, o := r.open(t, "alice@example.com")
			if err := o.CreateFolder(box, "Gone", "Gone"); err != nil {
				t.Fatal(err)
			}
			fillFolder(t, box, o, "INBOX", 1)
			fillFolder(t, box, o, "Gone", 4)
			before, err := o.Quota.Usage("test", true)
			if err != nil {
				t.Fatal(err)
			}
			if err := o.DeleteFolder(box, nil, "Gone", "Gone"); err != nil {
				t.Fatal(err)
			}
			after, err := o.Quota.Usage("test", true)
			if err != nil {
				t.Fatal(err)
			}
			if before.Messages-after.Messages != 4 || after.StorageBytes >= before.StorageBytes {
				t.Fatalf("usage %+v after deleting a folder of 4, %+v before", after, before)
			}
		})
	}
}
