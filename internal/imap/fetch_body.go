package imap

import (
	"io"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// fetchBody opens one message once for every attribute of one FETCH response
// that reads it: an encrypted body pays its key unwrap on each open. A body
// with random access is shared as independent views and closed with the
// response; one without it, or an open that failed, opens again per caller,
// as before.
type fetchBody struct {
	s  *session
	m  *mailbox.MessageMeta
	rc io.ReadCloser
	rr mailbox.RangeReader
}

func (b *fetchBody) open() (io.ReadCloser, error) {
	if b.rr != nil {
		return b.view()
	}
	rc, err := b.s.fetchSelected(b.m)
	if err != nil {
		return nil, err
	}
	rr, ok := rc.(mailbox.RangeReader)
	if !ok {
		return rc, nil
	}
	b.rc, b.rr = rc, rr
	return b.view()
}

// view is a reader over the shared body, at the size the body answers: a
// body whose size is not known, as one that does not decrypt to its end, is
// an error for this message, not a body of 0 bytes.
func (b *fetchBody) view() (io.ReadCloser, error) {
	size := b.rr.Size()
	if sr, ok := b.rr.(mailbox.SizeReader); ok {
		var err error
		if size, err = sr.SizeErr(); err != nil {
			return nil, err
		}
	}
	return bodyView{io.NewSectionReader(b.rr, 0, size)}, nil
}

func (b *fetchBody) close() {
	if b.rc != nil {
		_ = b.rc.Close()
		b.rc, b.rr = nil, nil
	}
}

// bodyView is one reader over a shared body; closing it leaves the body open.
type bodyView struct{ *io.SectionReader }

func (bodyView) Close() error { return nil }
