package maildir

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// arrivalRecords is the folder's records, uid by uid, with the base each one's
// file wears now.
func arrivalRecords(t *testing.T, box *userMailbox, idx mailbox.UserIndex, folder *mailbox.Folder) map[uint32]string {
	t.Helper()
	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[uint32]string, len(msgs))
	for _, m := range msgs {
		name, err := box.RecordPath("INBOX", m)
		if err != nil {
			t.Fatalf("record %d names no file: %v", m.UID, err)
		}
		out[m.UID] = maildirBase(name)
	}
	return out
}

func takeArrivals(t *testing.T, box *userMailbox, idx mailbox.UserIndex, folder *mailbox.Folder) {
	t.Helper()
	if _, err := box.ReconcileArrivals(nil, idx, folder); err != nil {
		t.Fatalf("the arrivals pass: %v", err)
	}
}

// appendListRow writes a row into the list as another implementation or a
// crashed writer would leave it, behind the cache's back.
func appendListRow(t *testing.T, box *userMailbox, row string) {
	t.Helper()
	f, err := os.OpenFile(box.uidListPath("INBOX"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(row + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// An arrival the folder already holds -- its file put back into new/ under the
// base its record names -- is tracked, not imported a second time (#2941).
func TestAnArrivalAlreadyRecordedIsNotImportedTwice(t *testing.T) {
	box, idx, folder := recSetup(t)
	const base = "1700007000.M1P1.mda"
	deliverToNewDir(t, box, base, "From: a@b\r\n\r\nonce\r\n")
	takeArrivals(t, box, idx, folder)
	before := arrivalRecords(t, box, idx, folder)
	if len(before) != 1 {
		t.Fatalf("the first pass left %d records, want 1", len(before))
	}

	// Back into new/, the way a delivery that crashed after its rename would
	// leave a file the index already took.
	dir := box.folderPath("INBOX")
	cur, err := filepath.Glob(filepath.Join(dir, "cur", base+"*"))
	if err != nil || len(cur) != 1 {
		t.Fatalf("the file is not in cur/: %v %v", cur, err)
	}
	if err := os.Rename(cur[0], filepath.Join(dir, "new", base)); err != nil {
		t.Fatal(err)
	}
	takeArrivals(t, box, idx, folder)

	after := arrivalRecords(t, box, idx, folder)
	if len(after) != 1 {
		t.Fatalf("the arrival now has %d records, want the 1 it had: %v", len(after), after)
	}
	for uid, b := range before {
		if after[uid] != b {
			t.Errorf("record %d names %q, it named %q", uid, after[uid], b)
		}
	}
}

// An arrival gone between the scan and the apply gets no record and stops
// nothing: a record for it would serve a body nobody can read (#2941).
func TestAnArrivalGoneBeforeTheApplyGetsNoRecord(t *testing.T) {
	box, idx, folder := recSetup(t)
	const keep, gone = "1700007100.M1P1.mda", "1700007100.M2P1.mda"
	deliverToNewDir(t, box, keep, "From: a@b\r\n\r\nkeep\r\n")
	deliverToNewDir(t, box, gone, "From: a@b\r\n\r\ngone\r\n")
	afterScan = func() {
		afterScan = nil
		matches, _ := filepath.Glob(filepath.Join(box.folderPath("INBOX"), "cur", gone+"*"))
		for _, m := range matches {
			if err := os.Remove(m); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { afterScan = nil }()
	takeArrivals(t, box, idx, folder)

	recs := arrivalRecords(t, box, idx, folder)
	if len(recs) != 1 {
		t.Fatalf("the pass left %d records, want 1: %v", len(recs), recs)
	}
	for _, b := range recs {
		if b != keep {
			t.Errorf("the record names %q, want %q", b, keep)
		}
	}
}

// An arrival whose list row names a uid below the next one with no record
// under it ends as it did with the whole folder read: it waits a pass, then
// takes a new uid, and the old one is not handed out again (#2176, #2941).
func TestAnArrivalWhoseRowHasNoRecordEndsAsBefore(t *testing.T) {
	box, idx, folder := recSetup(t)
	const base = "1700007200.M1P1.mda"
	deliverToNewDir(t, box, base, "From: a@b\r\n\r\nrow\r\n")
	if err := writeRowsAsReconcile(box, "INBOX", []listEntry{{uid: 7, filename: base}}); err != nil {
		t.Fatal(err)
	}
	takeArrivals(t, box, idx, folder)

	recs := arrivalRecords(t, box, idx, folder)
	if len(recs) != 1 {
		t.Fatalf("records %v, want one for %q", recs, base)
	}
	for uid, b := range recs {
		if b != base || uid <= 7 {
			t.Errorf("uid %d names %q, want %q above the uid 7 left without a record", uid, b, base)
		}
	}
}

// A list row that names a uid another message holds does not make the
// arrival tracked: by the uid alone it would be hidden behind that message.
// The arrival takes a uid of its own, and both messages are there (#2941).
func TestAnArrivalWhoseRowNamesAnotherMessagesUIDTakesItsOwn(t *testing.T) {
	box, idx, folder := recSetup(t)
	const held, arrival = "1700007300.M1P1.mda", "1700007300.M2P1.mda"
	deliverToNewDir(t, box, held, "From: a@b\r\n\r\nheld\r\n")
	takeArrivals(t, box, idx, folder)
	first := arrivalRecords(t, box, idx, folder)
	var heldUID uint32
	for uid, b := range first {
		if b == held {
			heldUID = uid
		}
	}
	if heldUID == 0 {
		t.Fatalf("the held message has no record: %v", first)
	}

	// A stale row: the arrival's base under the uid the held message has.
	deliverToNewDir(t, box, arrival, "From: a@b\r\n\r\narrival\r\n")
	appendListRow(t, box, itoa(heldUID)+" :"+arrival)
	takeArrivals(t, box, idx, folder)

	recs := arrivalRecords(t, box, idx, folder)
	if len(recs) != 2 {
		t.Fatalf("the folder holds %d records, want both messages: %v", len(recs), recs)
	}
	if recs[heldUID] != held {
		t.Errorf("uid %d names %q, want the held message %q", heldUID, recs[heldUID], held)
	}
	var bases []string
	for _, b := range recs {
		bases = append(bases, b)
	}
	sort.Strings(bases)
	if bases[0] != held || bases[1] != arrival {
		t.Errorf("the records name %v, want %q and %q", bases, held, arrival)
	}
	if uid, known, shared, err := box.listUIDOf("INBOX", arrival); err != nil || !known || shared || uid == heldUID {
		t.Errorf("the arrival's row: uid %d known %v shared %v (%v); want a uid of its own", uid, known, shared, err)
	}
}

// A delivery's reconcile lends the list map to no one, so the row the next
// delivery writes copies nothing (#2941).
func TestADeliveryCopiesNoListMap(t *testing.T) {
	box, idx, folder := recSetup(t)
	for i := 0; i < 50; i++ {
		deliverToNewDir(t, box, "1700007400.M"+itoa(uint32(i))+"P1.mda", "From: a@b\r\n\r\nx\r\n")
		takeArrivals(t, box, idx, folder)
	}
	before := ListMapCopies()
	for i := 50; i < 60; i++ {
		deliverToNewDir(t, box, "1700007400.M"+itoa(uint32(i))+"P1.mda", "From: a@b\r\n\r\nx\r\n")
		takeArrivals(t, box, idx, folder)
	}
	if got := ListMapCopies() - before; got != 0 {
		t.Errorf("ten arrivals passes copied the list map %d times, want 0", got)
	}
}

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

// A row another writer appended without moving the header's next uid is still
// the owner of its uid: the cached answer, not the header, refuses that uid to
// a second file, which the blind append would otherwise take: the header's
// next uid keeps its width, so nothing sends the write to the rewrite
// (#2083, #2941).
func TestAUIDARowHoldsAboveTheHeaderIsRefusedToAnother(t *testing.T) {
	box, _ := newBox(t, "u@x.com")
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	saveAndRecord(t, box, "INBOX", "From: a@b\r\n\r\nx\r\n", 1, nil)
	const foreign = "1700007500.M1P1.mda"
	appendListRow(t, box, "8 :"+foreign)
	if _, err := box.readUIDList("INBOX"); err != nil {
		t.Fatal(err)
	}
	body := "From: c@d\r\n\r\ny\r\n"
	second, _, _, err := box.Save("INBOX", strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = box.AssignUID("INBOX", second, 8); !errors.Is(err, mailbox.ErrUIDInUse) {
		t.Fatalf("a second file under the foreign row's uid 8 was not refused: %v", err)
	}
	rows := 0
	for _, rec := range readUIDList(t, box) {
		if strings.HasPrefix(rec, "8 ") {
			rows++
		}
	}
	if rows != 1 {
		t.Errorf("uid 8 has %d rows, want 1", rows)
	}
}

// The cache counts the bases a uid has, whichever way the rows came: whole
// from the file, or one by one. A base leaving a uid takes its count with it,
// so a uid shared once is not taken for shared forever (#2941).
func TestTheListCacheCountsTheBasesOfAUID(t *testing.T) {
	c := &folderCache{}
	c.setUIDsLocked(map[string]uint32{"a": 1, "b": 1, "c": 2}, nil, listStamp{})
	if _, known, shared := c.lookupLocked("a"); !known || !shared {
		t.Errorf("a: known %v shared %v, want a uid two bases name", known, shared)
	}
	if _, _, shared := c.lookupLocked("c"); shared {
		t.Error("c's uid is taken for shared")
	}
	owner := c.byUID[1]
	if other, taken := c.ownerLocked(1, owner); !taken || other == owner || (other != "a" && other != "b") {
		t.Errorf("the other base of uid 1 against %q: %q %v", owner, other, taken)
	}
	if _, taken := c.ownerLocked(2, "c"); taken {
		t.Error("uid 2 names only c, and another base was answered")
	}

	c.putLocked("c", 2) // the same row again: nothing changes
	c.putLocked("d", 1)
	if n := c.shared[1]; n != 3 {
		t.Errorf("uid 1 has %d bases counted, want 3", n)
	}
	c.putLocked("d", 5)
	if n := c.shared[1]; n != 2 {
		t.Errorf("after d left, uid 1 has %d bases counted, want 2", n)
	}
	c.putLocked(c.byUID[1], 6) // the base byUID names leaves: the other is named
	if _, shared := c.shared[1]; shared {
		t.Error("uid 1 is still counted shared with one base left")
	}
	if b := c.byUID[1]; b != "a" && b != "b" {
		t.Errorf("uid 1 names %q, want the base left on it", b)
	}
	c.putLocked("c", 7)
	if _, ok := c.byUID[2]; ok {
		t.Error("uid 2 still names c, which left it")
	}
}

// A row another writer appended with an explicit GUID reaches the cache by the
// tail, as the whole file would give it (#2941).
func TestATailRowKeepsItsGUID(t *testing.T) {
	box, idx, folder := recSetup(t)
	deliverToNewDir(t, box, "1700007600.M1P1.mda", "From: a@b\r\n\r\nx\r\n")
	takeArrivals(t, box, idx, folder)
	if _, err := box.readUIDList("INBOX"); err != nil {
		t.Fatal(err)
	}
	const g = "0102030405060708090a0b0c0d0e0f10"
	appendListRow(t, box, "9 G"+g+" :1700007600.M2P1.mda")
	if _, err := box.readUIDList("INBOX"); err != nil {
		t.Fatal(err)
	}
	c := box.folderCacheFor("INBOX")
	c.mu.Lock()
	got, ok := c.guidMap["1700007600.M2P1.mda"]
	c.mu.Unlock()
	if !ok || hex.EncodeToString(got[:]) != g {
		t.Errorf("the tail row's GUID: %x %v, want %s", got, ok, g)
	}
}

// A folder with no list answers every base unknown, without a map to lend.
func TestAFolderWithNoListKnowsNoBase(t *testing.T) {
	box, _ := newBox(t, "u@x.com")
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	if uid, known, shared, err := box.listUIDOf("INBOX", "1700007700.M1P1.mda"); err != nil || known || shared || uid != 0 {
		t.Errorf("no list: uid %d known %v shared %v err %v", uid, known, shared, err)
	}
}

// guidRecord puts a record at uid carrying guid, as a message the index took
// with its identity.
func guidRecord(t *testing.T, idx mailbox.UserIndex, folder *mailbox.Folder, uid uint32, guid [16]byte) {
	t.Helper()
	for {
		next, err := idx.AllocateUID(folder.ID)
		if err != nil {
			t.Fatal(err)
		}
		if next == uid {
			break
		}
	}
	if err := idx.AppendMessage(folder.ID, &mailbox.MessageMeta{UID: uid, GUID: guid, Size: 3}); err != nil {
		t.Fatal(err)
	}
}

// An arrival whose row alone names a uid, but whose GUID is not the record's
// there, is another message's uid: the arrival takes its own and the record
// stays (#2941).
func TestAnArrivalWhoseGUIDIsNotTheRecordsTakesItsOwnUID(t *testing.T) {
	box, idx, folder := recSetup(t)
	const arrival = "1700007800.M1P1.mda"
	guidRecord(t, idx, folder, 3, [16]byte{1})
	deliverToNewDir(t, box, arrival, "From: a@b\r\n\r\nx\r\n")
	appendListRow(t, box, "3 G"+hex.EncodeToString([]byte{2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})+" :"+arrival)
	takeArrivals(t, box, idx, folder)

	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].UID != 3 || msgs[0].GUID != [16]byte{1} {
		t.Fatalf("records %v, want the one at 3 kept and the arrival's own", uidsOfMsgs(msgs))
	}
	if uid, known, _, err := box.listUIDOf("INBOX", arrival); err != nil || !known || uid == 3 || uid != msgs[1].UID {
		t.Errorf("the arrival's row names uid %d (%v %v), its record is %d", uid, known, err, msgs[1].UID)
	}
}

// An arrival that shares its uid with another base but carries the record's
// GUID is that record's message: tracked, not imported again (#2941).
func TestAnArrivalSharingAUIDWithTheRecordsGUIDIsTracked(t *testing.T) {
	box, idx, folder := recSetup(t)
	const arrival = "1700007900.M1P1.mda"
	g := [16]byte{9, 8, 7}
	guidRecord(t, idx, folder, 4, g)
	deliverToNewDir(t, box, arrival, "From: a@b\r\n\r\nx\r\n")
	appendListRow(t, box, "4 :1700007900.M2P1.other")
	appendListRow(t, box, "4 G"+hex.EncodeToString(g[:])+" :"+arrival)
	takeArrivals(t, box, idx, folder)

	msgs, err := idx.GetMessages(folder.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].UID != 4 {
		t.Errorf("records %v, want the arrival's own at 4 and no second", uidsOfMsgs(msgs))
	}
}

func uidsOfMsgs(ms []*mailbox.MessageMeta) []uint32 {
	out := make([]uint32, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.UID)
	}
	return out
}
