package imap

import (
	"errors"
	"io"

	imaplib "github.com/emersion/go-imap/v2"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// wholeMessage is BODY[] or BODY[]<n.m>: the stored stream as it is served,
// CRLF already, never parsed into a header and a body and written back. A
// parse writes an empty header as CRLF, so a body of 0 bytes was served as 2
// against an RFC822.SIZE of 0. A RangeReader answers a range without reading
// the bytes before it.
func wholeMessage(s *imaplib.FetchItemBodySection) bool {
	return s.Specifier == imaplib.PartSpecifierNone && len(s.Part) == 0 &&
		len(s.HeaderFields) == 0 && len(s.HeaderFieldsNot) == 0
}

// all is the partial of a whole message read to its end.
var all = &imaplib.SectionPartial{Size: -1}

func orAll(p *imaplib.SectionPartial) *imaplib.SectionPartial {
	if p == nil {
		return all
	}
	return p
}

// readRange answers as the library's partial extraction does: nil past the
// end, the range clamped to what the message holds. A body that cannot be
// read, or whose size is not known, is an error, not a body of 0 bytes.
func readRange(r mailbox.RangeReader, p *imaplib.SectionPartial) ([]byte, error) {
	total := r.Size()
	if sr, ok := r.(mailbox.SizeReader); ok {
		var err error
		if total, err = sr.SizeErr(); err != nil {
			return nil, err
		}
	}
	if p.Offset > total {
		return nil, nil
	}
	n := total - p.Offset
	if p.Size >= 0 && p.Size < n {
		n = p.Size
	}
	buf := make([]byte, n)
	got, err := r.ReadAt(buf, p.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:got], nil
}

// readStreamRange is readRange over a body with no random access: the bytes
// before the range are read and dropped, nothing is parsed, so the range of a
// body that is not a parsable message is still the range (#2581).
func readStreamRange(r io.Reader, p *imaplib.SectionPartial) ([]byte, error) {
	skipped, err := io.CopyN(io.Discard, r, p.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if skipped < p.Offset {
		return nil, nil
	}
	src := r
	if p.Size >= 0 {
		src = io.LimitReader(r, p.Size)
	}
	return io.ReadAll(src)
}

// bodyReadErr keeps the first error a body's reader met that is not its end, so
// a section the library extracts from a body that failed under it is an
// error, not what was read before the failure.
type bodyReadErr struct {
	r   io.Reader
	err error
}

func (e *bodyReadErr) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && e.err == nil {
		e.err = err
	}
	return n, err
}
