// Package preview makes the short plain-text preview of a message that IMAP
// PREVIEW (RFC 8970) and JMAP Email/preview (RFC 8621 §4.1.4) show.
//
// The text is the one other servers cache under the same field and version
// byte, character for character: one message gives one preview whichever
// server cached it. That is why every rule here, odd ones included (the
// <title> text kept, &nbsp; kept as U+00A0, a bare & dropped, quoted lines
// used only when nothing else is there), is kept exactly; the table test in
// this package holds the answers a reference server gave for each case.
package preview

import (
	"io"
	"mime"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message"
	// Registers the charsets real mail carries (windows-1251, koi8-r, ...).
	_ "github.com/emersion/go-message/charset"
)

const (
	// MaxChars is the preview length in characters (code points): RFC 8970
	// §4 asks for at most 200, RFC 8621 §4.1.4 allows up to 256, and one
	// text serves both from one cache record.
	MaxChars = 200
	// Version is the byte a cache record of the preview starts with. It names
	// the algorithm, so a record written by any server using it can be served
	// by another.
	Version = "1"
)

// Part is one node of a message's MIME tree, as much of it as the choice of
// the preview part needs.
type Part struct {
	// Type and Subtype are lower case; both empty when the part has no
	// usable Content-Type, which counts as text.
	Type, Subtype string
	Children      []*Part
	// Text is the decoded body of a text leaf, in UTF-8. Other leaves leave
	// it empty: their bodies are never read for the preview.
	Text []byte
}

// NewPart makes a node from a Content-Type header value.
func NewPart(contentType string) *Part {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil || contentType == "" {
		return &Part{}
	}
	typ, sub, _ := strings.Cut(strings.ToLower(mt), "/")
	return &Part{Type: typ, Subtype: sub}
}

// IsText reports whether the body of this part can become the preview.
func (p *Part) IsText() bool { return p.Type == "" || p.Type == "text" }

// Choose returns the part the preview is made from, or nil when the message
// has none. A text part is taken as it is. In multipart/alternative a
// text/plain child wins over text/html, which wins over any other text
// child, and children that are themselves multipart are not looked into.
// Any other multipart gives its first child that has a usable part. Every
// other type, message/rfc822 included, gives nothing.
func Choose(p *Part) *Part {
	if p == nil {
		return nil
	}
	if p.IsText() {
		return p
	}
	if p.Type != "multipart" {
		return nil
	}
	if p.Subtype == "alternative" {
		var html, other *Part
		for _, c := range p.Children {
			if !c.IsText() {
				continue
			}
			switch c.Subtype {
			case "", "plain":
				return c
			case "html":
				html = c
			default:
				other = c
			}
		}
		if html != nil {
			return html
		}
		return other
	}
	for _, c := range p.Children {
		if s := Choose(c); s != nil {
			return s
		}
	}
	return nil
}

// Of returns the preview of a message tree: the empty string when it has no
// text part or the part holds no text.
func Of(root *Part) string {
	p := Choose(root)
	if p == nil {
		return ""
	}
	return FromText(p.Text, p.Type == "text" && p.Subtype == "html")
}

// Generate reads a message and returns its preview. Only the bodies of text
// leaves are read into memory; every other body is skipped. A body that fails
// to decode part way keeps what was decoded before the damage.
func Generate(r io.Reader) (string, error) {
	e, err := message.Read(r)
	if e == nil {
		return "", err
	}
	return Of(walk(e)), nil
}

func walk(e *message.Entity) *Part {
	p := NewPart(e.Header.Get("Content-Type"))
	if mr := e.MultipartReader(); mr != nil {
		for {
			sub, err := mr.NextPart()
			if err != nil {
				// io.EOF, or a broken boundary: the tree ends where the
				// parse stopped, as it does for a truncated message.
				break
			}
			p.Children = append(p.Children, walk(sub))
		}
		return p
	}
	if p.IsText() {
		p.Text, _ = io.ReadAll(e.Body)
	} else {
		_, _ = io.Copy(io.Discard, e.Body)
	}
	return p
}

// FromText makes the preview from the decoded text of the chosen part.
func FromText(text []byte, html bool) string {
	text = validUTF8(text)
	if html {
		text = htmlToText(text)
	}
	g := generator{
		snippet: snippetData{left: MaxChars},
		// One character is kept for the '>' the quoted text gets.
		quoted: snippetData{left: MaxChars - 1},
	}
	g.feed(text)
	if len(g.snippet.buf) > 0 {
		return trimLeadingSpace(g.snippet.buf)
	}
	if len(g.quoted.buf) > 0 {
		return ">" + trimLeadingSpace(g.quoted.buf)
	}
	return ""
}

type state int

const (
	stateNewline state = iota // at the start of a line
	stateNormal
	stateQuoted // in a line that began with '>'
)

type snippetData struct {
	buf  []byte
	left int // characters still allowed
}

type generator struct {
	snippet, quoted snippetData
	state           state
	addSpace        bool
}

// feed walks the text once. Lines starting with '>' fill the quoted text,
// which is used only when the rest gives nothing. Whitespace runs become one
// space, leading whitespace and a BOM are dropped, and the walk stops as soon
// as the unquoted text is full.
func (g *generator) feed(data []byte) {
	target := &g.snippet
	if g.state == stateQuoted {
		target = &g.quoted
	}
	for i := 0; i < len(data); {
		count := 1
		if g.state == stateNewline {
			if data[i] == '>' {
				g.state = stateQuoted
				i++
				target = &g.quoted
			} else {
				g.state = stateNormal
				target = &g.snippet
			}
		}
		if i < len(data) {
			g.add(target, data[i:], &count)
		}
		if g.snippet.left == 0 {
			return
		}
		i += count
	}
}

func (g *generator) add(t *snippetData, data []byte, count *int) {
	if len(data) >= 3 && ((data[0] == 0xEF && data[1] == 0xBB && data[2] == 0xBF) ||
		(data[0] == 0xBF && data[1] == 0xBB && data[2] == 0xEF)) {
		*count = 3
		return
	}
	if data[0] == 0 {
		return
	}
	if isSpace(data[0]) {
		if len(t.buf) > 0 {
			g.addSpace = true
		}
		if data[0] == '\n' {
			g.state = stateNewline
		}
		return
	}
	if t.left == 0 {
		return
	}
	t.left--
	if g.addSpace {
		if t.left == 0 {
			// No trailing space: the last character slot is given up.
			return
		}
		t.buf = append(t.buf, ' ')
		g.addSpace = false
		t.left--
	}
	n := min(utf8LeadLen(data[0]), len(data))
	t.buf = append(t.buf, data[:n]...)
	*count = n
}

// isSpace is C isspace in the C locale: space, \t, \n, \v, \f, \r. U+00A0
// and other Unicode spaces are text.
func isSpace(c byte) bool {
	return c == ' ' || (c >= '\t' && c <= '\r')
}

// utf8LeadLen is the sequence length a lead byte announces.
func utf8LeadLen(c byte) int {
	switch {
	case c < 0xC0:
		return 1
	case c < 0xE0:
		return 2
	case c < 0xF0:
		return 3
	case c < 0xF8:
		return 4
	case c < 0xFC:
		return 5
	case c < 0xFE:
		return 6
	}
	return 1
}

func trimLeadingSpace(b []byte) string {
	i := 0
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	return string(b[i:])
}

// validUTF8 replaces each byte that does not start a valid sequence with
// U+FFFD, so the walk above, which steps by lead bytes, never splits a
// character.
func validUTF8(b []byte) []byte {
	if utf8.Valid(b) {
		return b
	}
	out := make([]byte, 0, len(b)+8)
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n <= 1 {
			out = append(out, "�"...)
			b = b[1:]
			continue
		}
		out = append(out, b[:n]...)
		b = b[n:]
	}
	return out
}
