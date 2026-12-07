package mdbox

import (
	"bytes"
	"errors"
	"strconv"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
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
