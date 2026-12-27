package mailboxmetrics

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type streamBody struct{ io.Reader }

func (streamBody) Close() error { return nil }

type rangeBody struct{ *bytes.Reader }

func (rangeBody) Close() error { return nil }

type sizeBody struct{ streamBody }

func (sizeBody) SizeErr() (int64, error) { return 5, nil }

type rangeSizeBody struct{ rangeBody }

func (rangeSizeBody) SizeErr() (int64, error) { return 5, nil }

// The counted body offers what the body under it offers, and no more.
func TestTheCountedBodyKeepsWhatTheBodyOffers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rc            io.ReadCloser
		ranged, sized bool
	}{
		{"stream", streamBody{strings.NewReader("hello")}, false, false},
		{"range", rangeBody{bytes.NewReader([]byte("hello"))}, true, false},
		{"size", sizeBody{streamBody{strings.NewReader("hello")}}, false, true},
		{"range and size", rangeSizeBody{rangeBody{bytes.NewReader([]byte("hello"))}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := CountedBody("test-keep", 0, tc.rc)
			_, ranged := b.(mailbox.RangeReader)
			_, sized := b.(mailbox.SizeReader)
			if ranged != tc.ranged || sized != tc.sized {
				t.Fatalf("RangeReader %v, SizeReader %v; want %v, %v", ranged, sized, tc.ranged, tc.sized)
			}
		})
	}
}

// ReadAt is counted as Read is: its bytes go into body_read.
func TestAReadAtIsCountedAsARead(t *testing.T) {
	const driver = "test-readat"
	before, obs := IOCount(driver, OpBodyRead)
	b := CountedBody(driver, 0, rangeBody{bytes.NewReader([]byte("hello world"))})
	p := make([]byte, 5)
	if _, err := b.(mailbox.RangeReader).ReadAt(p, 6); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Read(make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	b.Close() //nolint:errcheck
	after, obs2 := IOCount(driver, OpBodyRead)
	if after-before != 8 || obs2 != obs+1 {
		t.Fatalf("body_read grew by %v bytes and %d observations, want 8 and 1", after-before, obs2-obs)
	}
}
