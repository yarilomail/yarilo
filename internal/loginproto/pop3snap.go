package loginproto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ControlMark, followed by a space and a mark, changes one mark of a POP3
// session: "del N" (DELE), "seen N" (a RETR of a message not read yet),
// "last N" (LAST) and "rset" (RSET: no deletions, no reads). N is a message
// number. It comes before the reply line of the command (docs-internal#652 §3).
const ControlMark = "MARK"

// ControlEnd, followed by a space and a reason, says the backend ends the
// session itself: the login pod does not resume it. POP3 reasons:
// "bad_commands" (too many bad commands) and "idle" (the idle timeout).
const ControlEnd = "END"

// POP3Snapshot is the state of a POP3 session in the TRANSACTION state: the
// listing fixed at the login and the marks its commands set (docs-internal#652
// §2.1). The backend sends the listing; the login pod adds the marks.
type POP3Snapshot struct {
	UIDValidity uint32
	// UIDs are the listing: message number i+1 is UIDs[i].
	UIDs []uint32
	// Deleted and Seen are indexed as UIDs.
	Deleted, Seen []bool
	// Last is the LAST answer: the highest message number read.
	Last int
}

const pop3SnapshotVersion = 1

// ErrPOP3Snapshot is a POP3 snapshot that does not decode or a mark that does
// not apply.
var ErrPOP3Snapshot = errors.New("loginproto: POP3 snapshot does not decode")

// NewPOP3Snapshot is the snapshot of a listing with no marks.
func NewPOP3Snapshot(uidValidity uint32, uids []uint32) *POP3Snapshot {
	return &POP3Snapshot{UIDValidity: uidValidity, UIDs: uids, Deleted: make([]bool, len(uids)), Seen: make([]bool, len(uids))}
}

// Encode writes s. The marks are bit maps of the listing's length: marks
// change the size by the few bytes of Last at most.
func (s *POP3Snapshot) Encode() []byte {
	n := len(s.UIDs)
	b := make([]byte, 0, 16+2*n+2*((n+7)/8))
	b = append(b, pop3SnapshotVersion)
	b = binary.AppendUvarint(b, uint64(s.UIDValidity))
	b = binary.AppendUvarint(b, uint64(n))
	b = appendUIDRuns(b, s.UIDs)
	b = appendBits(b, s.Deleted, n)
	b = appendBits(b, s.Seen, n)
	return binary.AppendUvarint(b, uint64(s.Last))
}

// appendUIDRuns writes ascending runs of UIDs as (gap, length) pairs; a UID
// out of order starts a run from 0.
func appendUIDRuns(b []byte, uids []uint32) []byte {
	var runs [][2]uint32
	for i := 0; i < len(uids); {
		j := i + 1
		for j < len(uids) && uids[j] == uids[j-1]+1 {
			j++
		}
		runs = append(runs, [2]uint32{uids[i], uint32(j - i)}) //nolint:gosec // bounded by the listing
		i = j
	}
	b = binary.AppendUvarint(b, uint64(len(runs)))
	var prev uint32
	for _, r := range runs {
		if r[0] >= prev {
			b = binary.AppendUvarint(b, uint64(r[0]-prev)<<1)
		} else {
			b = binary.AppendUvarint(b, uint64(r[0])<<1|1)
		}
		b = binary.AppendUvarint(b, uint64(r[1]))
		prev = r[0] + r[1]
	}
	return b
}

func appendBits(b []byte, bits []bool, n int) []byte {
	m := make([]byte, (n+7)/8)
	for i := 0; i < n && i < len(bits); i++ {
		if bits[i] {
			m[i/8] |= 1 << (i % 8)
		}
	}
	return append(b, m...)
}

// DecodePOP3Snapshot reads a POP3 snapshot. Every count is checked against
// what is left, so a hostile input allocates no more than its own size.
func DecodePOP3Snapshot(b []byte) (*POP3Snapshot, error) {
	r := snapReader{b: b}
	if v := r.byte(); r.err == nil && v != pop3SnapshotVersion {
		return nil, fmt.Errorf("%w: version %d", ErrPOP3Snapshot, v)
	}
	s := &POP3Snapshot{UIDValidity: r.uint32()}
	n := r.uvarint()
	// A message takes at least two bits of the maps.
	if r.err == nil && n > uint64(len(r.b))*4 {
		r.fail("listing past the end")
	}
	runs := r.uvarint()
	if r.err == nil && runs > uint64(len(r.b)) {
		r.fail("runs past the end")
	}
	var prev uint32
	for i := uint64(0); i < runs && r.err == nil; i++ {
		start, length := r.uvarint(), r.uvarint()
		if start&1 == 0 {
			start = uint64(prev) + start>>1
		} else {
			start >>= 1
		}
		if length == 0 || uint64(len(s.UIDs))+length > n || start+length > 1<<32 {
			r.fail("bad run")
			break
		}
		for k := uint64(0); k < length; k++ {
			s.UIDs = append(s.UIDs, uint32(start+k)) //nolint:gosec // checked above
		}
		prev = uint32(start + length) //nolint:gosec // checked above
	}
	if r.err == nil && uint64(len(s.UIDs)) != n {
		r.fail("runs do not cover the listing")
	}
	s.Deleted = r.bits(int(n)) //nolint:gosec // bounded by the input
	s.Seen = r.bits(int(n))    //nolint:gosec // bounded by the input
	last := r.uvarint()
	if r.err == nil && last > n {
		r.fail("last past the listing")
	}
	s.Last = int(last) //nolint:gosec // bounded by the listing
	if r.err == nil && len(r.b) != 0 {
		r.err = errors.New("trailing bytes")
	}
	if r.err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPOP3Snapshot, r.err)
	}
	return s, nil
}

func (r *snapReader) bits(n int) []bool {
	k := (n + 7) / 8
	if r.err != nil || len(r.b) < k {
		r.fail("bit map past the end")
		return nil
	}
	out := make([]bool, n)
	for i := range out {
		out[i] = r.b[i/8]&(1<<(i%8)) != 0
	}
	r.b = r.b[k:]
	return out
}

// Apply changes s by the mark of a ControlMark frame.
func (s *POP3Snapshot) Apply(mark string) error {
	kind, arg, _ := strings.Cut(mark, " ")
	if kind == "rset" {
		clear(s.Deleted)
		clear(s.Seen)
		return nil
	}
	n, err := strconv.Atoi(arg)
	switch {
	case err != nil:
		return fmt.Errorf("%w: mark %q", ErrPOP3Snapshot, mark)
	case kind == "last" && n >= 0 && n <= len(s.UIDs):
		s.Last = n
		return nil
	case n < 1 || n > len(s.UIDs):
		return fmt.Errorf("%w: mark %q past the listing", ErrPOP3Snapshot, mark)
	}
	switch kind {
	case "del":
		s.Deleted[n-1] = true
	case "seen":
		s.Seen[n-1] = true
	default:
		return fmt.Errorf("%w: mark %q", ErrPOP3Snapshot, mark)
	}
	return nil
}
