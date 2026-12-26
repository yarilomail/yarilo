package preview

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/emersion/go-message"
)

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// A text part of tens of megabytes is read only until the preview is full,
// and the preview is the one the whole part gives in a single piece.
func TestALargePartIsReadOnlyUntilThePreviewIsFull(t *testing.T) {
	const size = 40 << 20
	for _, tc := range []struct {
		name, contentType string
		html              bool
		body              string
	}{
		{"plain", "text/plain; charset=utf-8", false,
			strings.Repeat("Ще один рядок довгого листа, і ще, і ще.\r\n", size/64)},
		{"html", "text/html; charset=utf-8", true,
			"<html><head><style>p{margin:0}</style></head><body>" +
				strings.Repeat("<p>Paragraph &amp; more <b>bold</b> text.</p>\r\n", size/50)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := "From: a@example.test\r\nSubject: big\r\nMIME-Version: 1.0\r\nContent-Type: " +
				tc.contentType + "\r\n\r\n" + tc.body
			if len(msg) < 30<<20 {
				t.Fatalf("the message is only %d bytes", len(msg))
			}
			cr := &countingReader{r: strings.NewReader(msg)}
			got, err := Generate(cr)
			if err != nil {
				t.Fatal(err)
			}
			whole := fromChunks([]byte(tc.body), tc.html, len(tc.body))
			if got != whole {
				t.Errorf("streamed %q\nwhole    %q", got, whole)
			}
			if got == "" {
				t.Fatal("empty preview")
			}
			t.Logf("read %d of %d bytes", cr.n, len(msg))
			if cr.n > 1<<20 {
				t.Errorf("read %d bytes of a %d-byte message for a 200-character preview", cr.n, len(msg))
			}
		})
	}
}

// treeOf reads the whole message into a Part tree, the way JMAP has it.
func treeOf(r io.Reader) *Part {
	e, err := message.Read(r)
	if e == nil {
		_ = err
		return nil
	}
	return walkAll(e)
}

func walkAll(e *message.Entity) *Part {
	p := NewPart(e.Header.Get("Content-Type"))
	if mr := e.MultipartReader(); mr != nil {
		for {
			sub, err := mr.NextPart()
			if err != nil {
				break
			}
			p.Children = append(p.Children, walkAll(sub))
		}
		return p
	}
	if p.IsText() {
		p.Text, _ = io.ReadAll(e.Body)
	}
	return p
}

// The streaming walk IMAP uses and the tree JMAP builds pick the same part
// and give the same text for every reference message.
func TestTheStreamAndTheTreeAgree(t *testing.T) {
	for name, msg := range referenceMessages(t) {
		streamed, err := Generate(bytes.NewReader(msg))
		if err != nil {
			t.Fatal(err)
		}
		if tree := Of(treeOf(bytes.NewReader(msg))); tree != streamed {
			t.Errorf("%s: stream %q, tree %q", name, streamed, tree)
		}
	}
}
