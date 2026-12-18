package imaptext

import (
	"errors"
	"strings"
	"testing"

	imaplib "github.com/emersion/go-imap/v2"
)

const binaryTwoParts = "From: a@b\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=XX\r\n\r\n" +
	"--XX\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\ncaf=C3=A9\r\n" +
	"--XX\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\n\r\nAAEC\r\n--XX--\r\n"

// BINARY decodes each leaf by its own encoding and relabels it; a part names
// the leaf alone; an encoding nobody knows and bytes that do not decode are
// told apart.
func TestBinarySection(t *testing.T) {
	whole, err := BinarySection([]byte(binaryTwoParts), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"café\r\n", "\x00\x01\x02\r\n", "Content-Transfer-Encoding: binary", "Content-Type: multipart/mixed; boundary=XX"} {
		if !strings.Contains(string(whole), s) {
			t.Errorf("BINARY[] lacks %q:\n%q", s, whole)
		}
	}
	for _, tc := range []struct {
		part []int
		want string
	}{{[]int{1}, "café"}, {[]int{2}, "\x00\x01\x02"}} {
		got, err := BinarySection([]byte(binaryTwoParts), tc.part)
		if err != nil || strings.TrimRight(string(got), "\r\n") != tc.want {
			t.Errorf("BINARY[%v] = %q, %v; want %q", tc.part, got, err, tc.want)
		}
	}
	unknown := strings.Replace(binaryTwoParts, "Content-Transfer-Encoding: base64", "Content-Transfer-Encoding: x-uuencode", 1)
	if _, err := BinarySection([]byte(unknown), []int{2}); !errors.Is(err, ErrUnknownCTE) {
		t.Errorf("an unknown encoding: %v, want ErrUnknownCTE", err)
	}
	corrupt := strings.Replace(binaryTwoParts, "AAEC", "A@@C!", 1)
	if _, err := BinarySection([]byte(corrupt), []int{2}); !errors.Is(err, ErrInvalidMIME) {
		t.Errorf("bytes that do not decode: %v, want ErrInvalidMIME", err)
	}
	single := "From: a@b\r\nContent-Transfer-Encoding: base64\r\n\r\naGVsbG8=\r\n"
	if got, err := BinarySection([]byte(single), []int{1}); err != nil || string(got) != "hello" {
		t.Errorf("BINARY[1] of a single part = %q, %v", got, err)
	}
}

// <origin.count> cuts the decoded bytes as BODY[]<> cuts.
func TestBinaryPartial(t *testing.T) {
	b := []byte("0123456789")
	for _, tc := range []struct {
		p    *imaplib.SectionPartial
		want string
	}{
		{nil, "0123456789"},
		{&imaplib.SectionPartial{Offset: 2, Size: 3}, "234"},
		{&imaplib.SectionPartial{Offset: 8, Size: 10}, "89"},
		{&imaplib.SectionPartial{Offset: 10, Size: 1}, ""},
		{&imaplib.SectionPartial{Offset: 0, Size: -1}, "0123456789"},
	} {
		if got := string(BinaryPartial(b, tc.p)); got != tc.want {
			t.Errorf("partial %+v = %q, want %q", tc.p, got, tc.want)
		}
	}
}

// A header's addresses split the envelope's way: names as written, groups
// opened, a folded value one line.
func TestHeaderAddresses(t *testing.T) {
	got := HeaderAddresses("\"Doe, J\" <j@x.test>, =?UTF-8?B?0J7Qu9C10LrRgdCw?= <o@x.test>,\r\n team: a@x.test, b@x.test;, plain@x.test")
	want := []HeaderAddress{
		{"Doe, J", "j@x.test"}, {"=?UTF-8?B?0J7Qu9C10LrRgdCw?=", "o@x.test"},
		{"", "a@x.test"}, {"", "b@x.test"}, {"", "plain@x.test"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("address %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if u := Unfold("a\r\n  b\tc"); u != "a b c" {
		t.Errorf("Unfold = %q", u)
	}
}

// Quoted-printable decodes soft breaks, either case of hex and a bare LF, and
// refuses a broken escape.
func TestBinaryQuotedPrintable(t *testing.T) {
	msg := func(body string) []byte {
		return []byte("From: a@b\nContent-Transfer-Encoding: quoted-printable\n\n" + body)
	}
	for _, tc := range []struct{ body, want string }{
		{"caf=C3=A9", "café"},
		{"caf=c3=a9", "café"},
		{"long=\r\nline", "longline"},
		{"long=\nline", "longline"},
		{"a=20\r\nb", "a \r\nb"},
		{"trail   \r\nx", "trail\r\nx"},
	} {
		got, err := BinarySection(msg(tc.body), []int{1})
		if err != nil || string(got) != tc.want {
			t.Errorf("QP %q = %q, %v; want %q", tc.body, got, err, tc.want)
		}
	}
	if _, err := BinarySection(msg("bad=ZZ"), []int{1}); !errors.Is(err, ErrInvalidMIME) {
		t.Errorf("a broken escape: %v, want ErrInvalidMIME", err)
	}
}
