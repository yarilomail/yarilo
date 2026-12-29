package loginproto

import (
	"errors"
	"reflect"
	"testing"
)

// A POP3 snapshot reads back as written, marks included; marks of a short
// listing do not change its size.
func TestPOP3SnapshotRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name  string
		uids  []uint32
		marks []string
	}{
		{"empty", nil, nil},
		{"one run", []uint32{5, 6, 7, 8}, nil},
		{"gaps", []uint32{1, 3, 4, 10, 1000, 1001}, []string{"del 2", "seen 4", "last 4"}},
		{"out of order", []uint32{9, 10, 3, 4}, []string{"del 1", "del 4"}},
		{"reset", []uint32{1, 2, 3}, []string{"del 1", "seen 2", "rset", "seen 3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewPOP3Snapshot(77, tc.uids)
			bare := len(s.Encode())
			for _, m := range tc.marks {
				if err := s.Apply(m); err != nil {
					t.Fatal(err)
				}
			}
			b := s.Encode()
			if len(b) != bare {
				t.Errorf("size %d with marks, %d without", len(b), bare)
			}
			got, err := DecodePOP3Snapshot(b)
			if err != nil {
				t.Fatal(err)
			}
			if got.UIDValidity != 77 || got.Last != s.Last || !reflect.DeepEqual(append([]uint32(nil), got.UIDs...), append([]uint32(nil), s.UIDs...)) ||
				!reflect.DeepEqual(got.Deleted, s.Deleted) || !reflect.DeepEqual(got.Seen, s.Seen) {
				t.Fatalf("got %+v, want %+v", got, s)
			}
		})
	}
}

// A run of UIDs costs a few bytes, not a few per message: the listing of
// 10000 messages without gaps fits in the bit maps and a handful more.
func TestPOP3SnapshotListingCostsItsMaps(t *testing.T) {
	uids := make([]uint32, 10000)
	for i := range uids {
		uids[i] = uint32(i + 1)
	}
	if n := len(NewPOP3Snapshot(1, uids).Encode()); n > 2*(10000/8)+16 {
		t.Fatalf("%d bytes", n)
	}
}

// Each mark applies to its message, and a mark past the listing or of no
// known kind is refused.
func TestPOP3SnapshotMarks(t *testing.T) {
	for _, tc := range []struct {
		mark string
		ok   bool
		del  []bool
		seen []bool
		last int
	}{
		{"del 2", true, []bool{false, true, false}, []bool{false, false, false}, 0},
		{"seen 3", true, []bool{false, false, false}, []bool{false, false, true}, 0},
		{"last 3", true, []bool{false, false, false}, []bool{false, false, false}, 3},
		{"last 0", true, []bool{false, false, false}, []bool{false, false, false}, 0},
		{"del 0", false, nil, nil, 0},
		{"del 4", false, nil, nil, 0},
		{"seen x", false, nil, nil, 0},
		{"flag 1", false, nil, nil, 0},
		{"last 4", false, nil, nil, 0},
	} {
		s := NewPOP3Snapshot(1, []uint32{1, 2, 3})
		err := s.Apply(tc.mark)
		if (err == nil) != tc.ok {
			t.Errorf("%q: %v", tc.mark, err)
			continue
		}
		if !tc.ok {
			if !errors.Is(err, ErrPOP3Snapshot) {
				t.Errorf("%q: %v, want ErrPOP3Snapshot", tc.mark, err)
			}
			continue
		}
		if !reflect.DeepEqual(s.Deleted, tc.del) || !reflect.DeepEqual(s.Seen, tc.seen) || s.Last != tc.last {
			t.Errorf("%q: %+v", tc.mark, s)
		}
	}
}

// A snapshot that is cut, claims more than it holds, or has bytes left over
// does not decode.
func TestPOP3SnapshotRefusesBadInput(t *testing.T) {
	good := NewPOP3Snapshot(1, []uint32{1, 2, 3}).Encode()
	for _, tc := range []struct {
		name string
		b    []byte
	}{
		{"empty", nil},
		{"other version", append([]byte{9}, good[1:]...)},
		{"cut", good[:len(good)-2]},
		{"trailing", append(append([]byte(nil), good...), 0)},
		// version, uidvalidity 1, a listing of 2^32 messages, one run of all of them.
		{"huge listing", []byte{1, 1, 0x80, 0x80, 0x80, 0x80, 0x10, 1, 2, 0x80, 0x80, 0x80, 0x80, 0x10}},
		{"runs short of the listing", []byte{1, 1, 3, 1, 2, 2, 0, 0, 0}},
		{"last past the listing", []byte{1, 1, 1, 1, 2, 1, 0, 0, 2}},
	} {
		if _, err := DecodePOP3Snapshot(tc.b); !errors.Is(err, ErrPOP3Snapshot) {
			t.Errorf("%s: %v, want ErrPOP3Snapshot", tc.name, err)
		}
	}
}
