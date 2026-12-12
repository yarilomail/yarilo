package imap

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
)

type countingRange struct {
	*bytes.Reader
	read int64
}

func (c *countingRange) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.Reader.ReadAt(p, off)
	c.read += int64(n)
	return n, err
}

// TestRangeAnswersAsTheLibrary: BODY[]<n.m> from a RangeReader gives the
// bytes the library's extraction gives, reading only the range.
func TestRangeAnswersAsTheLibrary(t *testing.T) {
	body := make([]byte, 100000)
	_, _ = rand.Read(body)
	msg := append([]byte("From: a@b\r\nSubject: s\r\n\r\n"), body...)
	cases := []imaplib.SectionPartial{
		{Offset: 0, Size: 10}, {Offset: 50000, Size: 4096}, {Offset: int64(len(msg)) - 5, Size: 100},
		{Offset: int64(len(msg)), Size: 10}, {Offset: int64(len(msg)) + 1, Size: 10}, {Offset: 7, Size: 0},
	}
	for _, p := range cases {
		section := &imaplib.FetchItemBodySection{Partial: &p}
		if !wholeMessage(section) {
			t.Fatal("BODY[]<n.m> not recognised")
		}
		want := imapserver.ExtractBodySection(bytes.NewReader(msg), section)
		rr := &countingRange{Reader: bytes.NewReader(msg)}
		got, _ := readRange(rr, &p)
		if !bytes.Equal(got, want) || (got == nil) != (want == nil) {
			t.Fatalf("<%d.%d>: %d bytes (nil %v), library %d (nil %v)", p.Offset, p.Size, len(got), got == nil, len(want), want == nil)
		}
		if rr.read > p.Size {
			t.Fatalf("<%d.%d>: read %d bytes", p.Offset, p.Size, rr.read)
		}
	}
	for _, s := range []*imaplib.FetchItemBodySection{
		{Partial: &cases[0], Part: []int{1}},
		{Partial: &cases[0], Specifier: imaplib.PartSpecifierHeader},
		{Specifier: imaplib.PartSpecifierText},
	} {
		if wholeMessage(s) {
			t.Fatalf("%+v taken for the whole message", s)
		}
	}
	if !wholeMessage(&imaplib.FetchItemBodySection{}) {
		t.Fatal("BODY[] not recognised")
	}
}

// noSize is a body whose size is not known.
type noSize struct{ *bytes.Reader }

func (noSize) SizeErr() (int64, error) { return 0, errors.New("does not decrypt to its end") }

// A body whose size is not known is not served as one of 0 bytes.
func TestRangeOfABodyWithNoSizeIsNotServed(t *testing.T) {
	r := noSize{bytes.NewReader([]byte("From: a@b\r\n\r\nbody\r\n"))}
	if got, err := readRange(r, &imaplib.SectionPartial{Size: -1}); got != nil || err == nil {
		t.Fatalf("served %q, %v", got, err)
	}
}
