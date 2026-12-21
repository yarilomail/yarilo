package maildir

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/storage/idxrebuild"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// keywordedMessage is one reconciled message that a flag write gave $First:
// the index holds it, the file is renamed to its letter, and the keyword
// file names the letter, as a STORE leaves them.
func keywordedMessage(t *testing.T) (*userMailbox, mailbox.UserIndex, *mailbox.Folder, *mailbox.MessageMeta) {
	t.Helper()
	box, idx, folder := recSetup(t)
	deliverToCur(t, box, "1700000020.M1P1.host,S=20:2,", "From: a@b\r\n\r\nx\r\n")
	if _, err := box.ReconcileIndex(mailboxbase.Open(box, idx), idx, folder); err != nil {
		t.Fatal(err)
	}
	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("index = %v, err = %v", msgs, err)
	}
	m := msgs[0]
	res, err := writeFlagsTx(t, idx, folder.ID, map[uint32]mailbox.FlagsUpdate{
		m.UID: {Keywords: []string{"$First"}, Mode: mailbox.FlagsAdd},
	})
	if err != nil {
		t.Fatalf("update flags: %v", err)
	}
	stored, err := mailboxbase.MessagePath(box, "INBOX", m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.WriteFlags("INBOX", stored, res[m.UID].Flags, res[m.UID].Keywords); err != nil {
		t.Fatalf("write flags: %v", err)
	}
	if got := curName(t, box, "1700000020.M1P1.host,S=20"); got != "1700000020.M1P1.host,S=20:2,a" {
		t.Fatalf("the flag write named the file %s, want the letter a", got)
	}
	return box, idx, folder, m
}

func indexKeywords(t *testing.T, idx mailbox.UserIndex, folder *mailbox.Folder) *mailbox.MessageMeta {
	t.Helper()
	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("index = %v, err = %v", msgs, err)
	}
	return msgs[0]
}

// The walk read the keyword file before a flag write named the letter, and
// the directory after the write renamed the file: a current name decoded
// with an older table. Applied as read, it wrote "no keywords" over $First
// (#2957, three times on the gate runner).
func TestAWalkDecodesTheNameWithTheTableItHoldsTheListUnder(t *testing.T) {
	box, idx, folder, _ := keywordedMessage(t)
	kw := filepath.Join(box.folderPath("INBOX"), keywordsFileName)
	aside := filepath.Join(t.TempDir(), keywordsFileName)
	// As the walk found it: the name carries a, the table has no line yet.
	if err := os.Rename(kw, aside); err != nil {
		t.Fatal(err)
	}
	afterScan = func() {
		afterScan = nil
		// The writer's table lands before the walk takes the list.
		if err := os.Rename(aside, kw); err != nil {
			t.Errorf("restore the keyword file: %v", err)
		}
	}
	defer func() { afterScan = nil }()

	reconcileAgain(t, box, idx, folder)

	if got := indexKeywords(t, idx, folder).Keywords; !slices.Equal(got, []string{"$First"}) {
		t.Errorf("index keywords are %v after the walk, want [$First]: the name carries a and the keyword file names it", got)
	}
}

// A letter the keyword file does not name even when read under the list is
// still a keyword the message has: the record keeps its own set, and the
// system flags in the name still reach it.
func TestALetterNothingNamesLeavesTheRecordsKeywords(t *testing.T) {
	box, idx, folder, m := keywordedMessage(t)
	if err := os.Remove(filepath.Join(box.folderPath("INBOX"), keywordsFileName)); err != nil {
		t.Fatal(err)
	}
	cur := filepath.Join(box.folderPath("INBOX"), "cur")
	if err := os.Rename(filepath.Join(cur, "1700000020.M1P1.host,S=20:2,a"),
		filepath.Join(cur, "1700000020.M1P1.host,S=20:2,Sa")); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(metricUnnamedKeywordLetter.WithLabelValues(lockSiteReconcileApply))

	reconcileAgain(t, box, idx, folder)

	got := indexKeywords(t, idx, folder)
	if got.UID != m.UID {
		t.Fatalf("the message is uid %d, was %d", got.UID, m.UID)
	}
	if !slices.Equal(got.Keywords, []string{"$First"}) {
		t.Errorf("index keywords are %v, want [$First] kept: the letter is named nowhere, not absent", got.Keywords)
	}
	if !hasString(got.Flags, `\Seen`) {
		t.Errorf("index flags are %v, want \\Seen from the name", got.Flags)
	}
	if n := testutil.ToFloat64(metricUnnamedKeywordLetter.WithLabelValues(lockSiteReconcileApply)) - before; n != 1 {
		t.Errorf("the unnamed letter was counted %v times, want 1", n)
	}
}

// The kept set is the one the pass read: a change the index took after the
// read is not undone by it.
func TestAKeptSetDoesNotUndoAChangeTheIndexTookSince(t *testing.T) {
	box, idx, folder, m := keywordedMessage(t)
	if err := os.Remove(filepath.Join(box.folderPath("INBOX"), keywordsFileName)); err != nil {
		t.Fatal(err)
	}
	cur := filepath.Join(box.folderPath("INBOX"), "cur")
	if err := os.Rename(filepath.Join(cur, "1700000020.M1P1.host,S=20:2,a"),
		filepath.Join(cur, "1700000020.M1P1.host,S=20:2,Sa")); err != nil {
		t.Fatal(err)
	}
	// Another process's STORE commits its index half while the walk holds
	// the list, after the walk read the records.
	afterRecordsRead = func() {
		afterRecordsRead = nil
		if _, err := writeFlagsTx(t, idx, folder.ID, map[uint32]mailbox.FlagsUpdate{
			m.UID: {Keywords: []string{"$Later"}, Mode: mailbox.FlagsAdd},
		}); err != nil {
			t.Errorf("the concurrent change: %v", err)
		}
	}
	defer func() { afterRecordsRead = nil }()

	reconcileAgain(t, box, idx, folder)

	if got := indexKeywords(t, idx, folder).Keywords; !slices.Contains(got, "$Later") {
		t.Errorf("index keywords are %v: the walk wrote back the set it read over a later change", got)
	}
}

// A rebuild writes what it scanned into the index: scanned with the list
// held, so no flag write renames a file between the two.
func TestARebuildScansWithTheListHeld(t *testing.T) {
	box, idx, folder, _ := keywordedMessage(t)
	path := box.uidListPath("INBOX")
	var site string
	keywordFileRead = func(string) {
		if h, ok := listHolders.Load(path); ok {
			site = h.(listHolder).site
		}
	}
	defer func() { keywordFileRead = nil }()

	if _, err := idxrebuild.RebuildFolder(mailboxbase.Open(box, idx), idx, folder); err != nil {
		t.Fatal(err)
	}
	if site != lockSiteRebuildScan {
		t.Errorf("the rebuild's scan read the keyword file with the list held by %q, want %q", site, lockSiteRebuildScan)
	}
}

// A rebuild that meets a letter nothing names keeps the record's keywords,
// as the walk does.
func TestARebuildKeepsTheKeywordsOfALetterNothingNames(t *testing.T) {
	box, idx, folder, _ := keywordedMessage(t)
	if err := os.Remove(filepath.Join(box.folderPath("INBOX"), keywordsFileName)); err != nil {
		t.Fatal(err)
	}
	cur := filepath.Join(box.folderPath("INBOX"), "cur")
	if err := os.Rename(filepath.Join(cur, "1700000020.M1P1.host,S=20:2,a"),
		filepath.Join(cur, "1700000020.M1P1.host,S=20:2,Sa")); err != nil {
		t.Fatal(err)
	}
	before := testutil.ToFloat64(metricUnnamedKeywordLetter.WithLabelValues(lockSiteRebuildScan))

	if _, err := idxrebuild.RebuildFolder(mailboxbase.Open(box, idx), idx, folder); err != nil {
		t.Fatal(err)
	}
	f, err := idx.OpenFolder("INBOX", folder.UIDValidity)
	if err != nil {
		t.Fatal(err)
	}
	got := indexKeywords(t, idx, f)
	if !slices.Equal(got.Keywords, []string{"$First"}) {
		t.Errorf("index keywords after the rebuild are %v, want [$First] kept", got.Keywords)
	}
	if !hasString(got.Flags, `\Seen`) {
		t.Errorf("index flags after the rebuild are %v, want \\Seen from the name", got.Flags)
	}
	if n := testutil.ToFloat64(metricUnnamedKeywordLetter.WithLabelValues(lockSiteRebuildScan)) - before; n != 1 {
		t.Errorf("the rebuild's unnamed letter was counted %v times, want 1", n)
	}
}

// The same window the other way: the name already carries a keyword the
// index does not have yet, and the table naming its letter lands between the
// scan and the apply. Decoded as scanned the letter is unnamed and the record
// keeps its empty set; decoded under the list the name is the truth.
func TestAWalkTakesAKeywordWhoseLetterTheTableNamedAfterTheScan(t *testing.T) {
	box, idx, folder := recSetup(t)
	const base = "1700000021.M1P1.host,S=20"
	deliverToCur(t, box, base+":2,", "From: a@b\r\n\r\nx\r\n")
	if _, err := box.ReconcileIndex(mailboxbase.Open(box, idx), idx, folder); err != nil {
		t.Fatal(err)
	}
	cur := filepath.Join(box.folderPath("INBOX"), "cur")
	if err := os.Rename(filepath.Join(cur, base+":2,"), filepath.Join(cur, base+":2,a")); err != nil {
		t.Fatal(err)
	}
	afterScan = func() {
		afterScan = nil
		writeKeywordFile(t, box, "0 $First\n")
	}
	defer func() { afterScan = nil }()

	reconcileAgain(t, box, idx, folder)

	if got := indexKeywords(t, idx, folder).Keywords; !slices.Equal(got, []string{"$First"}) {
		t.Errorf("index keywords are %v, want [$First]: under the list the keyword file names the letter the file carries", got)
	}
}
