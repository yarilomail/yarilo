package mailcrypt

import (
	"bytes"
	"errors"
	"io"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/agestream"
)

// ErrNotForFolder refuses a sealed body handed to a folder whose key does not
// open it.
var ErrNotForFolder = errors.New("mailcrypt: the sealed body does not open with the folder's key")

// Sealed is a body already sealed for the folder it is saved to, by Rewrap
// (§14.5): the store writes its bytes as they are. The plaintext's sizes come
// with it, since the store cannot count them on ciphertext: Size bytes, LFNoCR
// of them bare LFs.
type Sealed struct {
	Bytes  []byte
	Size   int64
	LFNoCR int64
}

// WithSealed is the plaintext r travelling with its sealed form: the store
// counts and checks the plaintext as for any save, and writes the sealed bytes
// instead of sealing (SealedOf).
func WithSealed(r io.Reader, s *Sealed) io.Reader { return sealedBody{Reader: r, s: s} }

type sealedBody struct {
	io.Reader
	s *Sealed
}

// SealedOf is the sealed form a body reader carries, nil for a plain one.
func SealedOf(r io.Reader) *Sealed {
	if b, ok := r.(sealedBody); ok {
		return b.s
	}
	return nil
}

// Rewrap moves a body sealed under from to the folder of to, by a new header
// and the payload as it is; plain is its plaintext, read by the caller, for
// the sizes. A body from does not open is refused.
func Rewrap(from, to *Layer, sealed []byte, plain []byte) (*Sealed, error) {
	if to == nil || to.noKey || !to.Writes() {
		return nil, ErrNoFolderKey
	}
	rcpts, err := to.recipients()
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := agestream.Rewrap(&out, bytes.NewReader(sealed), from.identities(), rcpts...); err != nil {
		return nil, err
	}
	var lf int64
	prevCR := false
	for _, b := range plain {
		if b == '\n' && !prevCR {
			lf++
		}
		prevCR = b == '\r'
	}
	return &Sealed{Bytes: out.Bytes(), Size: int64(len(plain)), LFNoCR: lf}, nil
}

// FolderView reports whether l is a folder's view (For) that differs from the
// layer: folder keys seal or read in it.
func (l *Layer) FolderView() bool { return l != nil && l.base != nil }

// RewrapBody writes src, an age body this view opens, with a new header for
// the view's recipients; the payload is copied as it is (MAILCRYPT §14.5,
// §14.9).
func (l *Layer) RewrapBody(dst io.Writer, src io.Reader) error {
	if l == nil || l.keyless || l.noKey || !l.Writes() {
		return ErrNoFolderKey
	}
	rcpts, err := l.recipients()
	if err != nil {
		return err
	}
	return agestream.Rewrap(dst, src, l.identities(), rcpts...)
}

// RewrapFromLayer is RewrapBody for a body from's identities open: a
// plaintext record shared by several folders, sealed once for one folder and
// re-wrapped for each other (MAILCRYPT §14.9).
func (l *Layer) RewrapFromLayer(dst io.Writer, src io.Reader, from *Layer) error {
	if l == nil || l.keyless || l.noKey || !l.Writes() {
		return ErrNoFolderKey
	}
	rcpts, err := l.recipients()
	if err != nil {
		return err
	}
	return agestream.Rewrap(dst, src, from.identities(), rcpts...)
}

// WriteSealed writes s as it is, after checking that this folder's view opens
// it: a body sealed for another key is never stored where nobody can read it.
func (l *Layer) WriteSealed(dst io.Writer, s *Sealed) error {
	if l != nil && (l.keyless || l.noKey) {
		return l.countFailure("seal", ErrNoFolderKey)
	}
	r, err := age.Decrypt(bytes.NewReader(s.Bytes), l.identities()...)
	if err != nil {
		return l.countFailure("seal", ErrNotForFolder)
	}
	var one [1]byte
	if _, err := r.Read(one[:]); err != nil && !errors.Is(err, io.EOF) {
		return l.countFailure("seal", ErrNotForFolder)
	}
	if _, err := dst.Write(s.Bytes); err != nil {
		return err
	}
	metricSealed.WithLabelValues(l.driverName()).Inc()
	return nil
}

func (l *Layer) identities() []age.Identity {
	if l == nil {
		return nil
	}
	return l.o.Identities
}
