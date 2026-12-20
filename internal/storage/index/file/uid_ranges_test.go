package file

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailindex"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// seqSetContains is the walk the by-uid read replaced: every record, kept when
// the set holds its uid. The tests below hold the new read to its answers.
func seqSetContains(s mailbox.SeqSet, uid uint32) bool {
	if len(s) == 0 {
		return true
	}
	for _, r := range s {
		if r.From == 0 && r.To == 0 {
			return true
		}
		hi := r.To
		if hi == 0 {
			hi = ^uint32(0)
		}
		if uid >= r.From && uid <= hi {
			return true
		}
	}
	return false
}

// walkAnswer is what the old read answered for set: the whole folder read,
// filtered by seqSetContains.
func walkAnswer(t *testing.T, h *userHandle, folderID uint64, set mailbox.SeqSet) []*mailbox.MessageMeta {
	t.Helper()
	all, err := h.GetMessages(folderID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	var out []*mailbox.MessageMeta
	for _, m := range all {
		if seqSetContains(set, m.UID) {
			out = append(out, m)
		}
	}
	return out
}

func uidsOf(ms []*mailbox.MessageMeta) []uint32 {
	out := make([]uint32, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.UID)
	}
	return out
}

// fillFolder appends n messages to the folder, each with a size of its own so
// a record read from the wrong place shows.
func fillFolder(t *testing.T, h *userHandle, folderID uint64, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		uid, err := h.AllocateUID(folderID)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.AppendMessage(folderID, &mailbox.MessageMeta{UID: uid, Size: 1000 + uid}); err != nil {
			t.Fatal(err)
		}
	}
}

func expungeUIDs(t *testing.T, h *userHandle, folderID uint64, uids ...uint32) {
	t.Helper()
	tx, err := h.Begin(folderID)
	if err != nil {
		t.Fatal(err)
	}
	for _, uid := range uids {
		tx.Expunge(uid)
	}
	if _, err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
}

func openHandle(t *testing.T, home string) (*userHandle, *mailbox.Folder) {
	t.Helper()
	h, ok := New().OpenUser(&mailbox.UserInfo{Username: "u1@d00001.test", Home: home}).(*userHandle)
	if !ok {
		t.Fatal("the index no longer hands out a user handle")
	}
	f, err := h.OpenFolder("INBOX", 1)
	if err != nil {
		t.Fatal(err)
	}
	return h, f
}

func sameAnswer(t *testing.T, name string, got, want []*mailbox.MessageMeta) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: the by-uid read answered uids %v, the walk %v", name, uidsOf(got), uidsOf(want))
	}
}

// A read by uid answers what the walk over every record answered, record for
// record and in the same order, for any set (#2941).
func TestAReadByUIDAnswersWhatTheWalkAnswered(t *testing.T) {
	const n = 2*mailindex.ChunkRecords + 44 // three chunks, the last short
	home := t.TempDir()
	h, f := openHandle(t, home)
	fillFolder(t, h, f.ID, n)
	// Holes from an expunge: one inside the first chunk, a run straddling the
	// first chunk boundary, and the folder's first record.
	expungeUIDs(t, h, f.ID, 1, 50, 128, 129, 130)

	all, err := h.GetMessages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != n-5 {
		t.Fatalf("the folder holds %d records, want %d", len(all), n-5)
	}
	first, last := all[0].UID, all[len(all)-1].UID

	cases := map[string]mailbox.SeqSet{
		"one uid":                    {{From: 7, To: 7}},
		"several ranges":             {{From: 3, To: 9}, {From: 200, To: 210}, {From: 290, To: 295}},
		"overlapping ranges":         {{From: 10, To: 40}, {From: 30, To: 60}, {From: 55, To: 55}},
		"adjacent ranges":            {{From: 10, To: 20}, {From: 21, To: 30}},
		"ranges out of order":        {{From: 250, To: 260}, {From: 5, To: 6}},
		"a uid in a hole":            {{From: 50, To: 50}},
		"a range of holes":           {{From: 128, To: 130}},
		"below the first record":     {{From: 0, To: first - 1}},
		"above the last record":      {{From: last + 1, To: last + 100}},
		"open-ended from the last":   {{From: last, To: 0}},
		"open-ended from a hole":     {{From: 129, To: 0}},
		"a range past its end":       {{From: 9, To: 3}},
		"everything by an empty set": {},
		"everything by 1:*":          {{From: 1, To: 0}},
		"everything by 0:0":          {{From: 0, To: 0}},
		"a whole range over all":     {{From: 1, To: ^uint32(0)}},
	}
	for name, set := range cases {
		got, err := h.GetMessages(f.ID, set)
		if err != nil {
			t.Fatal(err)
		}
		sameAnswer(t, name, got, walkAnswer(t, h, f.ID, set))
	}

	// The first and the last record of every chunk, one uid at a time and as
	// the edge of a range: the search's off-by-one lands exactly there.
	for ci := 0; ci*mailindex.ChunkRecords < len(all); ci++ {
		lo := ci * mailindex.ChunkRecords
		hi := min(lo+mailindex.ChunkRecords, len(all)) - 1
		for _, seq := range []int{lo, hi} {
			uid := all[seq].UID
			for name, set := range map[string]mailbox.SeqSet{
				"alone":      {{From: uid, To: uid}},
				"as the end": {{From: uid - 1, To: uid}},
				"as a start": {{From: uid, To: uid + 1}},
				"one before": {{From: uid - 1, To: uid - 1}},
				"one after":  {{From: uid + 1, To: uid + 1}},
			} {
				got, err := h.GetMessages(f.ID, set)
				if err != nil {
					t.Fatal(err)
				}
				sameAnswer(t, fmt.Sprintf("chunk %d seq %d uid %d %s", ci, seq, uid, name), got, walkAnswer(t, h, f.ID, set))
			}
		}
	}

	// A fresh process reads the base lazily, chunk by chunk.
	h2, f2 := openHandle(t, home)
	for name, set := range cases {
		got, err := h2.GetMessages(f2.ID, set)
		if err != nil {
			t.Fatal(err)
		}
		sameAnswer(t, "reopened, "+name, got, walkAnswer(t, h2, f2.ID, set))
	}
}

// An empty folder answers nothing to any set.
func TestAReadByUIDOfAnEmptyFolderAnswersNothing(t *testing.T) {
	h, f := openHandle(t, t.TempDir())
	for _, set := range []mailbox.SeqSet{{}, {{From: 1, To: 0}}, {{From: 1, To: 1}}, {{From: 5, To: 9}}} {
		got, err := h.GetMessages(f.ID, set)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Errorf("an empty folder answered %v to %v", uidsOf(got), set)
		}
	}
}

// A folder that grows across a chunk boundary between two reads answers the
// new records to the second, in this process and in another.
func TestAReadByUIDSeesAFolderGrowAcrossAChunk(t *testing.T) {
	home := t.TempDir()
	h, f := openHandle(t, home)
	fillFolder(t, h, f.ID, mailindex.ChunkRecords-2)
	reader, rf := openHandle(t, home)
	set := mailbox.SeqSet{{From: mailindex.ChunkRecords - 3, To: mailindex.ChunkRecords + 3}}
	before, err := reader.GetMessages(rf.ID, set)
	if err != nil {
		t.Fatal(err)
	}
	if got := uidsOf(before); !reflect.DeepEqual(got, []uint32{mailindex.ChunkRecords - 3, mailindex.ChunkRecords - 2}) {
		t.Fatalf("before the growth the read answered %v", got)
	}
	fillFolder(t, h, f.ID, 6)
	for name, hh := range map[string]*userHandle{"writer": h, "reader": reader} {
		hf := f
		if hh == reader {
			hf = rf
		}
		got, err := hh.GetMessages(hf.ID, set)
		if err != nil {
			t.Fatal(err)
		}
		sameAnswer(t, name, got, walkAnswer(t, hh, hf.ID, set))
		if len(got) != 7 {
			t.Errorf("%s: after the growth the read answered %v, want 7 records", name, uidsOf(got))
		}
	}
}

// A read of a few uids visits those records, not the folder.
func TestAReadByUIDVisitsOnlyWhatItAnswers(t *testing.T) {
	h, f := openHandle(t, t.TempDir())
	fillFolder(t, h, f.ID, 3*mailindex.ChunkRecords)
	before := RecordsRead()
	got, err := h.GetMessages(f.ID, mailbox.SeqSet{{From: 5, To: 6}, {From: 300, To: 300}})
	if err != nil {
		t.Fatal(err)
	}
	if visited := RecordsRead() - before; visited != 3 || len(got) != 3 {
		t.Errorf("a read of three uids visited %d records and answered %d", visited, len(got))
	}
}
