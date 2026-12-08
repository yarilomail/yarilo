package mdbox

import (
	"bytes"
	"errors"
	"strconv"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox/mdboxmap"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SplitRecord (MAILCRYPT §14.9): the old record loses its reference only
// after the repoint, which sees the new record placed; a repoint that fails
// leaves the old record's references as they were and the new one with none.
func TestSplitRecordUnreferencesAfterTheRepoint(t *testing.T) {
	u := lockedMdbox(t, t.TempDir(), "", lockstest.Server(t)(), mailcrypt.New(mailcrypt.Options{}))
	body := "Subject: s\r\n\r\nsplit me\r\n"
	name, _, guid, err := u.Save("INBOX", bytes.NewBufferString(body), 1, int64(len(body)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := strconv.ParseUint(name, 10, 32)
	m := &mailbox.MessageMeta{UID: 1, MapUID: uint32(key), GUID: guid}
	refs := func(k uint32) int {
		mp, err := u.openMap()
		if err != nil {
			t.Fatal(err)
		}
		e, ok, err := mp.LookupReloaded(k)
		if err != nil || !ok {
			t.Fatalf("map_uid %d: %v %v", k, ok, err)
		}
		return int(e.RefCount)
	}

	var failed uint32
	boom := errors.New("index write failed")
	if err := u.SplitRecord("INBOX", m, []byte(body), func(k uint32) error { failed = k; return boom }); !errors.Is(err, boom) {
		t.Fatalf("a failed repoint: %v", err)
	}
	if refs(m.MapUID) != 1 || refs(failed) != 0 {
		t.Fatalf("after a failed repoint: old %d refs, new %d", refs(m.MapUID), refs(failed))
	}

	var placed uint32
	if err := u.SplitRecord("INBOX", m, []byte(body), func(k uint32) error {
		placed = k
		if refs(m.MapUID) != 1 || refs(k) != 1 {
			t.Errorf("at the repoint: old %d refs, new %d", refs(m.MapUID), refs(k))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if refs(m.MapUID) != 0 || refs(placed) != 1 || placed == m.MapUID {
		t.Fatalf("after the split: old %d refs, new %d (%d)", refs(m.MapUID), refs(placed), placed)
	}
}

// A split stopped after its repoint but before the journal marked it: the
// journal still says placing, the folder names the new record, and the resume
// takes from the old record the reference the split moved, only that one.
func TestResumeSplitBeforeTheMark(t *testing.T) {
	u := lockedMdbox(t, t.TempDir(), "", lockstest.Server(t)(), mailcrypt.New(mailcrypt.Options{}))
	body := "Subject: s\r\n\r\nsplit me\r\n"
	name, _, guid, err := u.Save("INBOX", bytes.NewBufferString(body), 1, int64(len(body)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := strconv.ParseUint(name, 10, 32)
	m := &mailbox.MessageMeta{UID: 1, MapUID: uint32(key), GUID: guid}
	mp, _ := u.openMap()
	if err := mp.UpdateRefcounts([]uint32{m.MapUID}, +1); err != nil { // a copy in another folder
		t.Fatal(err)
	}
	var placed uint32
	TestSplitCrash = func(stage string) bool { return stage == splitRepointed }
	t.Cleanup(func() { TestSplitCrash = nil })
	_ = u.SplitRecord("INBOX", m, []byte(body), func(k uint32) error { placed = k; return nil })
	// As if the crash came before the mark: the journal still says placing.
	j, _, _ := u.readSplitJournal()
	j.Stage = splitPlacing
	if err := u.writeSplitJournal(j); err != nil {
		t.Fatal(err)
	}
	left, err := u.ResumeSplit(func(string) (map[uint32]uint32, error) { return map[uint32]uint32{m.UID: placed}, nil })
	if err != nil || left != 0 {
		t.Fatalf("resume: %d %v", left, err)
	}
	refs := func(k uint32) int {
		e, _, _ := mp.LookupReloaded(k)
		return int(e.RefCount)
	}
	if refs(m.MapUID) != 1 || refs(placed) != 1 {
		t.Fatalf("after the resume: old %d refs (the other folder's), new %d", refs(m.MapUID), refs(placed))
	}
	if _, ok, _ := u.PendingSplit(); ok {
		t.Fatal("the journal stays after the resume")
	}
}

// The resume's two guards, each alone (MAILCRYPT §14.9). A record of the same
// message placed before the journal that no row of the folder names (a copy
// another folder shares, its trailer naming this one) is below the journal's
// mark and keeps its reference; a record placed after it that another row of
// the folder names keeps its reference too. Only the split's orphan, above
// the mark and named by no row, gives its reference back.
func TestResumeSplitReleasesOnlyItsOrphan(t *testing.T) {
	for _, guard := range []string{"below the mark", "named by another row"} {
		t.Run(guard, func(t *testing.T) {
			u := lockedMdbox(t, t.TempDir(), "", lockstest.Server(t)(), mailcrypt.New(mailcrypt.Options{}))
			body := "Subject: s\r\n\r\nsplit me\r\n"
			name, _, guid, err := u.Save("INBOX", bytes.NewBufferString(body), 1, int64(len(body)), nil, nil, [16]byte{})
			if err != nil {
				t.Fatal(err)
			}
			key, _ := strconv.ParseUint(name, 10, 32)
			m := &mailbox.MessageMeta{UID: 1, MapUID: uint32(key), GUID: guid}
			mp, _ := u.openMap()
			refs := func(k uint32) int {
				e, _, _ := mp.LookupReloaded(k)
				return int(e.RefCount)
			}
			var kept uint32
			if guard == "below the mark" {
				// The same message saved again into INBOX, its record then
				// shared by another folder alone.
				n, _, _, err := u.Save("INBOX", bytes.NewBufferString(body), 2, int64(len(body)), nil, nil, guid)
				if err != nil {
					t.Fatal(err)
				}
				k, _ := strconv.ParseUint(n, 10, 32)
				kept = uint32(k)
			}
			var placed uint32
			TestSplitCrash = func(stage string) bool { return stage == splitPlacing }
			t.Cleanup(func() { TestSplitCrash = nil })
			_ = u.SplitRecord("INBOX", m, []byte(body), func(k uint32) error { placed = k; return nil })
			TestSplitCrash = nil
			j, _, _ := u.readSplitJournal()
			// The crash came before the repoint: placed is the newest record.
			mp.EachRecordReloaded(func(e mdboxmap.MapEntry) error { //nolint:errcheck
				if e.UID >= j.Below {
					placed = e.UID
				}
				return nil
			})
			rows := map[uint32]uint32{1: m.MapUID}
			orphan := placed
			if guard == "named by another row" {
				kept = placed
				rows[7] = placed // a copy inside the folder, made before the resume
				orphan = 0
			}
			if _, err := u.ResumeSplit(func(string) (map[uint32]uint32, error) { return rows, nil }); err != nil {
				t.Fatal(err)
			}
			if refs(kept) != 1 {
				t.Fatalf("the record the guard keeps (%d) has %d refs", kept, refs(kept))
			}
			if orphan != 0 && refs(orphan) != 0 {
				t.Fatalf("the split's orphan (%d) keeps %d refs", orphan, refs(orphan))
			}
			if refs(m.MapUID) != 1 {
				t.Fatalf("the old record has %d refs, want its one", refs(m.MapUID))
			}
		})
	}
}
