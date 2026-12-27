package loginproto

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Snapshot is the state of an IMAP session as the client sees it: what a
// backend needs to open the same session for the same client elsewhere. The
// backend writes one after each change of the view (docs-internal#635 §2.2);
// the login pod keeps the last one and hands it to the next backend.
type Snapshot struct {
	// Seq numbers the snapshots of one session, from 1.
	Seq uint64
	// Enabled are the extensions the client turned on with ENABLE.
	Enabled []string
	// Selected is the selected folder; empty when none is selected.
	Selected string
	// Examine says the folder was opened read-only.
	Examine bool
	// UIDValidity is the selected folder's.
	UIDValidity uint32
	// ViewModSeq is a low-water mark: every change with a modseq up to it has
	// been told to the client.
	ViewModSeq uint64
	// ViewUIDNext is one above the highest UID the client has been told of.
	ViewUIDNext uint32
	// ViewCount is the message count the client knows.
	ViewCount uint32
	// Keywords are the keywords the client was told of in FLAGS.
	Keywords []string
	// SearchRes is the saved search result ($) as a UID set, empty for none.
	SearchRes string
	// Recent is the \Recent set of this session as a UID set, and
	// ClaimsRecent whether the session claims new arrivals as recent: a FETCH
	// written again must show the same FLAGS.
	Recent       string
	ClaimsRecent bool
	// Notify is the NOTIFY SET in force as JSON (imap.NotifyOptions), empty
	// for none.
	Notify string
}

// ErrSnapshot is a snapshot that does not decode.
var ErrSnapshot = errors.New("loginproto: snapshot does not decode")

const (
	snapFlagSelected = 1 << iota
	snapFlagExamine
	snapFlagClaimsRecent
)

// Encode writes s in the current version.
func (s *Snapshot) Encode() []byte {
	b := make([]byte, 0, 128+len(s.Selected)+len(s.SearchRes)+len(s.Recent)+len(s.Notify))
	b = append(b, SnapshotVersion)
	b = binary.AppendUvarint(b, s.Seq)
	var fl byte
	if s.Selected != "" {
		fl |= snapFlagSelected
	}
	if s.Examine {
		fl |= snapFlagExamine
	}
	if s.ClaimsRecent {
		fl |= snapFlagClaimsRecent
	}
	b = append(b, fl)
	b = appendList(b, s.Enabled)
	b = appendString(b, s.Selected)
	b = binary.AppendUvarint(b, uint64(s.UIDValidity))
	b = binary.AppendUvarint(b, s.ViewModSeq)
	b = binary.AppendUvarint(b, uint64(s.ViewUIDNext))
	b = binary.AppendUvarint(b, uint64(s.ViewCount))
	b = appendList(b, s.Keywords)
	b = appendString(b, s.SearchRes)
	b = appendString(b, s.Recent)
	b = appendString(b, s.Notify)
	return b
}

// DecodeSnapshot reads a snapshot. Every length is checked against what is
// left, so a hostile input allocates no more than its own size.
func DecodeSnapshot(b []byte) (*Snapshot, error) {
	r := snapReader{b: b}
	if v := r.byte(); r.err == nil && v != SnapshotVersion {
		return nil, fmt.Errorf("%w: version %d", ErrSnapshot, v)
	}
	s := &Snapshot{}
	s.Seq = r.uvarint()
	fl := r.byte()
	s.Enabled = r.list()
	s.Selected = r.string()
	s.UIDValidity = r.uint32()
	s.ViewModSeq = r.uvarint()
	s.ViewUIDNext = r.uint32()
	s.ViewCount = r.uint32()
	s.Keywords = r.list()
	s.SearchRes = r.string()
	s.Recent = r.string()
	s.Notify = r.string()
	if r.err == nil && len(r.b) != 0 {
		r.err = errors.New("trailing bytes")
	}
	if r.err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSnapshot, r.err)
	}
	s.Examine = fl&snapFlagExamine != 0
	s.ClaimsRecent = fl&snapFlagClaimsRecent != 0
	if (fl&snapFlagSelected != 0) != (s.Selected != "") {
		return nil, fmt.Errorf("%w: selected flag and folder disagree", ErrSnapshot)
	}
	return s, nil
}

func appendString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}

func appendList(b []byte, l []string) []byte {
	b = binary.AppendUvarint(b, uint64(len(l)))
	for _, s := range l {
		b = appendString(b, s)
	}
	return b
}

type snapReader struct {
	b   []byte
	err error
}

func (r *snapReader) fail(msg string) {
	if r.err == nil {
		r.err = errors.New(msg)
	}
	r.b = nil
}

func (r *snapReader) byte() byte {
	if r.err != nil || len(r.b) == 0 {
		r.fail("short")
		return 0
	}
	v := r.b[0]
	r.b = r.b[1:]
	return v
}

func (r *snapReader) uvarint() uint64 {
	if r.err != nil {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.fail("bad number")
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *snapReader) uint32() uint32 {
	v := r.uvarint()
	if v > 1<<32-1 {
		r.fail("number over 32 bits")
		return 0
	}
	return uint32(v)
}

func (r *snapReader) string() string {
	n := r.uvarint()
	if r.err != nil {
		return ""
	}
	if n > uint64(len(r.b)) {
		r.fail("string past the end")
		return ""
	}
	s := string(r.b[:n])
	r.b = r.b[n:]
	return s
}

func (r *snapReader) list() []string {
	n := r.uvarint()
	if r.err != nil {
		return nil
	}
	// Each entry takes at least one byte, its length.
	if n > uint64(len(r.b)) {
		r.fail("list past the end")
		return nil
	}
	var l []string
	for i := uint64(0); i < n && r.err == nil; i++ {
		l = append(l, r.string())
	}
	return l
}
