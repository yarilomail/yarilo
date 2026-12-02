package mailops

import (
	"fmt"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// countFixture is an account of four folders: three hold mail whose records
// carry its size, "Old" holds mail whose records carry none, as a converted or
// older store leaves it. want is what the mail weighs.
func countFixture(t *testing.T, driver string) (*mailboxbase.Box, *mailbox.UserInfo, []string, quota.Usage) {
	t.Helper()
	info := &mailbox.UserInfo{Username: "u1@example.com", Home: t.TempDir(), Driver: driver}
	var store mailbox.UserMailbox
	switch driver {
	case "maildir":
		store = maildir.New(maildir.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	case "sdbox":
		store = dboxv2.New(dboxv2.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	case "mdbox":
		store = mdbox.New(mdbox.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	}
	t.Cleanup(func() { store.Close() }) //nolint:errcheck
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	idx := fileindex.New(fileindex.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	t.Cleanup(func() { idx.Close() }) //nolint:errcheck
	folders := []string{"INBOX", "A", "B", "Old"}
	var want quota.Usage
	for fi, name := range folders {
		if name != "INBOX" {
			if err := store.Create(name); err != nil {
				t.Fatal(err)
			}
		}
		f, err := idx.OpenFolder(name, 1)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 3 + fi {
			body := fmt.Sprintf("From: a@b\r\nSubject: %s %d\r\n\r\n%s\r\n", name, i, strings.Repeat("x", 10*(i+1)))
			saved, vsize, guid, err := store.Save(name, strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			m := &mailbox.MessageMeta{GUID: guid}
			if name != "Old" {
				m.Size, m.VSize = uint32(len(body)), vsize
			}
			if err := mailboxbase.RecordSaved(idx, store, f.ID, name, saved, m); err != nil {
				t.Fatal(err)
			}
			want.StorageBytes += int64(len(body))
			want.Messages++
		}
	}
	return mailboxbase.Open(store, idx), info, folders, want
}

// The usage a delivery's check takes is the one it took when the quota opened,
// sized and listed every folder apart: same sum, sizeless records filled
// first, on every driver (#2722).
func TestOneReadAFolderCountsWhatThreeDid(t *testing.T) {
	lim := quota.ParseRules([]string{"*:storage=10G"})
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			box, info, folders, want := countFixture(t, driver)
			if md, err := box.Metadata(mustFolder(t, box, "Old").ID); err != nil || md.VSize != 0 {
				t.Fatalf("the fixture is not sizeless: Old sums %d (%v)", md.VSize, err)
			}
			q := newQuota(QuotaConfig{}, box, info, true)
			if got := q.countFilled(folders, lim); got != want {
				t.Errorf("one read a folder counts %+v, the mail is %+v", got, want)
			}

			// The way it was counted before: open, fill, size, folder by folder.
			old, _, _, _ := countFixture(t, driver)
			var before quota.Usage
			for _, name := range folders {
				f := mustFolder(t, old, name)
				if _, err := old.FillSizeless(f); err != nil {
					t.Fatal(err)
				}
				md, err := old.Metadata(f.ID)
				if err != nil {
					t.Fatal(err)
				}
				before.StorageBytes += int64(md.VSize)
				before.Messages += int64(md.Messages)
			}
			if before != want {
				t.Errorf("three reads a folder count %+v, the mail is %+v", before, want)
			}
		})
	}
}

func mustFolder(t *testing.T, box *mailboxbase.Box, name string) *mailbox.Folder {
	t.Helper()
	f, err := box.Folder(name, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func indexReads(t *testing.T) uint64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == "fileindex_read_seconds" {
			return mf.GetMetric()[0].GetHistogram().GetSampleCount()
		}
	}
	return 0
}

// A count outside a delivery reads no more than before: a session's usage
// goes through the counting box, one read a folder, and the fallback a box
// that settles on open keeps is the open and the size, never the sizeless
// list a count does not use (#2722).
func TestAUsageCountOutsideADeliveryReadsNoMore(t *testing.T) {
	box, info, folders, _ := countFixture(t, "sdbox")
	for _, name := range folders {
		mustFolder(t, box, name)
	}
	q := newQuota(QuotaConfig{}, box, info, false)
	before := indexReads(t)
	if _, err := q.Usage("test", false); err != nil {
		t.Fatal(err)
	}
	if got := indexReads(t) - before; got != uint64(len(folders)) {
		t.Errorf("a session's usage over %d folders read the index %d times, want one a folder", len(folders), got)
	}
	before = indexReads(t)
	for _, name := range folders {
		if _, err := box.CountFolder(name); err != nil {
			t.Fatal(err)
		}
	}
	if got := indexReads(t) - before; got != uint64(2*len(folders)) {
		t.Errorf("counting %d folders on a session box read the index %d times, want two a folder (open, size)", len(folders), got)
	}
}
