package preview

import (
	"bytes"
	"strconv"
	"unicode/utf8"
)

type htmlState int

const (
	htmlText htmlState = iota
	htmlTag
	htmlTagDQuoted
	htmlTagDQuotedEscape
	htmlTagSQuoted
	htmlTagSQuotedEscape
	htmlComment
	htmlCommentEnd // "--" seen, waiting for '>'
	htmlScript
	htmlStyle
	htmlCDATA
)

// htmlConverter turns HTML into the text the preview is cut from. It is not a
// parser and is not meant to be one: it keeps text, drops tags, comments,
// <script> and <style>, decodes the HTML 4.01 entities, and puts one space
// where a tag was. Text inside <blockquote> comes out as lines starting with
// '>', so the preview treats it as quoted. <head> and <title> are not
// special: a title's text is part of the output.
type htmlConverter struct {
	state      htmlState
	quoteLevel int
	addNewline bool
	out        []byte
	// last is the last byte drained from out, so a space after a tag is
	// decided the same whether or not a chunk boundary fell before it.
	last    byte
	hasLast bool
}

// drain returns the text made so far and empties out for the next chunk.
func (ht *htmlConverter) drain() []byte {
	text := ht.out
	if n := len(text); n > 0 {
		ht.last, ht.hasLast = text[n-1], true
	}
	ht.out = nil
	return text
}

func isHTMLSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

// parse consumes data and returns how much of it was used. It stops early
// only at a construct cut off by the end of the input (a tag name, an entity,
// a comment's "--", a closing </script>, </style> or "]]>"); the caller hands
// that tail back with the next chunk, or drops it at the end of the body.
// The state at the stop is the state at the start of the tail, so parsing the
// tail again with more input gives what one call over all of it would.
func (ht *htmlConverter) parse(data []byte) int {
	size := len(data)
	for i := 0; i < size; i++ {
		c := data[i]
		switch ht.state {
		case htmlText:
			switch c {
			case '<':
				ret := ht.tagName(data[i+1:])
				if ret == 0 {
					return i
				}
				i += ret - 1
			case '&':
				ret := ht.entity(data[i+1:])
				if ret == 0 {
					return i
				}
				i += ret - 1
			default:
				ht.out = append(ht.out, c)
			}
		case htmlTag:
			switch c {
			case '"':
				ht.state = htmlTagDQuoted
			case '\'':
				ht.state = htmlTagSQuoted
			case '>':
				ht.state = htmlText
				if ht.quoteLevel > 0 {
					ht.out = append(ht.out, '\n', '>')
				} else if ht.addNewline {
					ht.out = append(ht.out, '\n')
				}
				ht.addNewline = false
				ht.space()
			}
		case htmlTagDQuoted:
			if c == '"' {
				ht.state = htmlTag
			} else if c == '\\' {
				ht.state = htmlTagDQuotedEscape
			}
		case htmlTagDQuotedEscape:
			ht.state = htmlTagDQuoted
		case htmlTagSQuoted:
			if c == '\'' {
				ht.state = htmlTag
			} else if c == '\\' {
				ht.state = htmlTagSQuotedEscape
			}
		case htmlTagSQuotedEscape:
			ht.state = htmlTagSQuoted
		case htmlComment:
			if c == '-' {
				if i+1 == size {
					return i
				}
				if data[i+1] == '-' {
					ht.state = htmlCommentEnd
					i++
				}
			}
		case htmlCommentEnd:
			if c == '>' {
				ht.state = htmlText
			} else if !isHTMLSpace(c) {
				ht.state = htmlComment
			}
		case htmlScript, htmlStyle:
			end := "</script>"
			if ht.state == htmlStyle {
				end = "</style>"
			}
			if c == '<' {
				n := min(size-i, len(end))
				if bytes.EqualFold(data[i:i+n], []byte(end[:n])) {
					if n < len(end) {
						return i
					}
					ht.space()
					ht.state = htmlText
					i += len(end) - 1
				}
			}
		case htmlCDATA:
			if c == ']' {
				n := min(size-i, 3)
				if bytes.EqualFold(data[i:i+n], []byte("]]>"[:n])) {
					if n < 3 {
						return i
					}
					ht.state = htmlText
					i += 2
					continue
				}
			}
			ht.out = append(ht.out, c)
		}
	}
	return size
}

// space adds one space unless the output already ends in a space or newline.
func (ht *htmlConverter) space() {
	last, has := ht.last, ht.hasLast
	if n := len(ht.out); n > 0 {
		last, has = ht.out[n-1], true
	}
	if has && last != ' ' && last != '\n' {
		ht.out = append(ht.out, ' ')
	}
}

func hasFoldPrefix(data []byte, prefix string) bool {
	return len(data) >= len(prefix) && bytes.EqualFold(data[:len(prefix)], []byte(prefix))
}

// tagName looks at what follows '<' and returns how many bytes, the '<'
// counted, the caller steps over; 0 means the name is cut off by the end of
// the input.
func (ht *htmlConverter) tagName(data []byte) int {
	size := len(data)
	endsName := func(c byte) bool { return isHTMLSpace(c) || c == '>' }
	switch {
	case size >= 3 && string(data[:3]) == "!--":
		ht.state = htmlComment
		return 3 + 1
	case size >= 7 && hasFoldPrefix(data, "script") && endsName(data[6]):
		ht.state = htmlScript
		return 7 + 1
	case size >= 6 && hasFoldPrefix(data, "style") && endsName(data[5]):
		ht.state = htmlStyle
		return 6 + 1
	case size >= 8 && hasFoldPrefix(data, "![CDATA["):
		ht.state = htmlCDATA
		return 8 + 1
	case size >= 11 && hasFoldPrefix(data, "blockquote") && endsName(data[10]):
		ht.quoteLevel++
		ht.state = htmlTag
		return 1
	case ht.quoteLevel > 0 && hasFoldPrefix(data, "/blockquote>"):
		ht.quoteLevel--
		ht.addNewline = true
		ht.state = htmlTag
		return 1
	}
	if size < 12 {
		// Without the end of the name in sight it could still be one of the
		// names above.
		whole := false
		for _, c := range data {
			if endsName(c) {
				whole = true
				break
			}
		}
		if !whole {
			return 0
		}
	}
	ht.state = htmlTag
	return 1
}

// entity decodes the reference after '&' and returns how many bytes, the '&'
// counted, the caller steps over; 0 means it is cut off by the end of the
// input. A name longer than nine bytes or broken by whitespace drops only
// the '&'. An unknown name is dropped whole.
func (ht *htmlConverter) entity(data []byte) int {
	i := 0
	for ; i < len(data); i++ {
		if isHTMLSpace(data[i]) || i >= 10 {
			return 1
		}
		if data[i] == ';' {
			break
		}
	}
	if i == len(data) {
		return 0
	}
	if r, ok := entityRune(string(data[:i])); ok {
		ht.out = utf8.AppendRune(ht.out, r)
	}
	return i + 2
}

func entityRune(name string) (rune, bool) {
	if r, ok := entities[name]; ok {
		return r, true
	}
	if len(name) < 2 || name[0] != '#' {
		return 0, false
	}
	var v uint64
	var err error
	if name[1] == 'x' && isHexDigits(name[2:]) {
		v, err = strconv.ParseUint(name[2:], 16, 32)
	} else if isDecDigits(name[1:]) {
		v, err = strconv.ParseUint(name[1:], 10, 32)
	} else {
		return 0, false
	}
	if err != nil || v > 0x10FFFF || (v >= 0xD800 && v <= 0xDFFF) {
		return 0, false
	}
	return rune(v), true
}

func isHexDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func isDecDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
