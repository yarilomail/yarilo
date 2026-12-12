package imap_test

import (
	"testing"

	"github.com/emersion/go-imap/v2"
)

// BINARY.SIZE of every section equals the length of what BINARY of that
// section sends, also when a part after it is base64: a size computed from an
// earlier part must not pick up the later part's decoding.
func TestBinarySizeEqualsBinaryWhenALaterPartIsBase64(t *testing.T) {
	c := startAuthClient(t, "user@test.com", "testpass")
	defer func() { c.Logout().Wait() }() //nolint:errcheck

	raw := "From: a@b\r\n" +
		"To: c@d\r\n" +
		"Subject: mixed\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b1\"\r\n" +
		"\r\n" +
		"--b1\r\n" +
		"Content-Type: text/plain; charset=us-ascii\r\n" +
		"\r\n" +
		"first part, plain text\r\n" +
		"--b1\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		// 60 bytes of data, two encoded lines
		"QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\r\n" +
		"QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB\r\n" +
		"--b1--\r\n"
	appendWithFlags(t, c, "INBOX", []byte(raw))
	if _, err := c.Select("INBOX", nil).Wait(); err != nil {
		t.Fatalf("SELECT: %v", err)
	}

	for _, part := range [][]int{nil, {1}, {2}} {
		seq := imap.SeqSet{}
		seq.AddNum(1)
		msgs, err := c.Fetch(seq, &imap.FetchOptions{
			BinarySection:     []*imap.FetchItemBinarySection{{Part: part}},
			BinarySectionSize: []*imap.FetchItemBinarySectionSize{{Part: part}},
		}).Collect()
		if err != nil {
			t.Fatalf("FETCH BINARY%v: %v", part, err)
		}
		if len(msgs) != 1 || len(msgs[0].BinarySection) != 1 || len(msgs[0].BinarySectionSize) != 1 {
			t.Fatalf("FETCH BINARY%v: unexpected reply shape %+v", part, msgs)
		}
		sent := len(msgs[0].BinarySection[0].Bytes)
		size := int(msgs[0].BinarySectionSize[0].Size)
		if size != sent {
			t.Errorf("section %v: BINARY.SIZE %d, BINARY sends %d bytes", part, size, sent)
		}
	}
}
