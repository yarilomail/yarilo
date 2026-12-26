package backendapi

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message/textproto"

	"github.com/yarilomail/yarilo/v2/internal/imaptext"
	"github.com/yarilomail/yarilo/v2/internal/msgcache"
)

// The field families named by a prefix: hdr.<name>[.<filter>], body.<section>
// and binary.<section>, as the reference names them. A section is IMAP's, with
// commas for the spaces of a field list: body.1.HEADER.FIELDS(From,To).
const (
	prefixHdr    = "hdr."
	prefixBody   = "body."
	prefixBinary = "binary."
)

var hdrFilters = map[string]bool{"": true, "utf8": true, "address": true, "address_name": true, "address_name.utf8": true}

// prefixedField reports whether f is one of the three families; body.snippet
// and body.preview are fields of their own.
func prefixedField(f string) bool {
	if f == "body.snippet" || f == "body.preview" {
		return false
	}
	return strings.HasPrefix(f, prefixHdr) || strings.HasPrefix(f, prefixBody) || strings.HasPrefix(f, prefixBinary)
}

// checkPrefixedField refuses a family field that cannot be read, before
// anything is.
func checkPrefixedField(f string) error {
	switch {
	case strings.HasPrefix(f, prefixHdr):
		name, filter := splitHdrField(f)
		if name == "" || !hdrFilters[filter] {
			return fmt.Errorf("field %q: want hdr.<name> with no filter or .utf8, .address, .address_name, .address_name.utf8", f)
		}
	case strings.HasPrefix(f, prefixBinary):
		if _, err := parseBinarySection(strings.TrimPrefix(f, prefixBinary)); err != nil {
			return fmt.Errorf("field %q: %w", f, err)
		}
	default:
		if _, err := parseBodySection(strings.TrimPrefix(f, prefixBody)); err != nil {
			return fmt.Errorf("field %q: %w", f, err)
		}
	}
	return nil
}

func splitHdrField(f string) (name, filter string) {
	name = strings.TrimPrefix(f, prefixHdr)
	if i := strings.IndexByte(name, '.'); i >= 0 {
		return name[:i], name[i+1:]
	}
	return name, ""
}

// prefixedValue answers a family field from the message's bytes.
func prefixedValue(f string, raw []byte) (any, error) {
	switch {
	case strings.HasPrefix(f, prefixHdr):
		return hdrValue(f, raw)
	case strings.HasPrefix(f, prefixBinary):
		part, _ := parseBinarySection(strings.TrimPrefix(f, prefixBinary))
		b, err := imaptext.BinarySection(raw, part)
		if err != nil {
			return nil, err
		}
		return base64.StdEncoding.EncodeToString(b), nil
	}
	item, _ := parseBodySection(strings.TrimPrefix(f, prefixBody))
	// A section the message cannot give is empty, as IMAP FETCH answers it.
	b := imapserver.ExtractBodySection(bytes.NewReader(raw), item)
	return base64.StdEncoding.EncodeToString(b), nil
}

// hdrValue is every header of the name, one per line, unfolded: as written,
// decoded to UTF-8, or the addresses or display names in it.
func hdrValue(f string, raw []byte) (string, error) {
	name, filter := splitHdrField(f)
	h, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil && h.Len() == 0 {
		return "", err
	}
	var out []string
	for _, v := range (msgcache.RawHeader{H: h}).RawValues(name) {
		v = strings.TrimSpace(imaptext.Unfold(v))
		switch filter {
		case "":
			out = append(out, v)
		case "utf8":
			out = append(out, decodeWords(v))
		default:
			for _, a := range imaptext.HeaderAddresses(v) {
				switch filter {
				case "address":
					out = append(out, a.Address)
				case "address_name":
					out = append(out, a.Name)
				default:
					out = append(out, decodeWords(a.Name))
				}
			}
		}
	}
	return strings.Join(out, "\n"), nil
}

func decodeWords(v string) string {
	if dec, err := wordDecoder.DecodeHeader(v); err == nil {
		return dec
	}
	return v
}

// parseBodySection reads an IMAP section: part numbers, then HEADER, TEXT,
// MIME (after a part), or HEADER.FIELDS[.NOT] with a field list.
func parseBodySection(spec string) (*imaplib.FetchItemBodySection, error) {
	item := &imaplib.FetchItemBodySection{Peek: true}
	rest := spec
	for rest != "" {
		head, tail, _ := strings.Cut(rest, ".")
		n, err := strconv.Atoi(head)
		if err != nil {
			break
		}
		if n <= 0 {
			return nil, fmt.Errorf("part number %q", head)
		}
		item.Part = append(item.Part, n)
		rest = tail
	}
	var list string
	if i := strings.IndexByte(rest, '('); i >= 0 {
		if !strings.HasSuffix(rest, ")") {
			return nil, errors.New("a field list is not closed")
		}
		rest, list = rest[:i], rest[i+1:len(rest)-1]
	}
	switch strings.ToUpper(rest) {
	case "":
		item.Specifier = imaplib.PartSpecifierNone
	case "HEADER":
		item.Specifier = imaplib.PartSpecifierHeader
	case "TEXT":
		item.Specifier = imaplib.PartSpecifierText
	case "MIME":
		if len(item.Part) == 0 {
			return nil, errors.New("MIME names a part's header: it needs a part number")
		}
		item.Specifier = imaplib.PartSpecifierMIME
	case "HEADER.FIELDS", "HEADER.FIELDS.NOT":
		fields := strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' })
		if len(fields) == 0 {
			return nil, fmt.Errorf("%s needs a field list", rest)
		}
		item.Specifier = imaplib.PartSpecifierHeader
		if strings.HasSuffix(strings.ToUpper(rest), ".NOT") {
			item.HeaderFieldsNot = fields
		} else {
			item.HeaderFields = fields
		}
		return item, nil
	default:
		return nil, fmt.Errorf("unknown section %q", spec)
	}
	if list != "" {
		return nil, fmt.Errorf("a field list belongs to HEADER.FIELDS only: %q", spec)
	}
	return item, nil
}

// parseBinarySection reads BINARY's section: part numbers only (RFC 3516).
func parseBinarySection(spec string) ([]int, error) {
	if spec == "" {
		return nil, nil
	}
	var part []int
	for _, s := range strings.Split(spec, ".") {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("a binary section is part numbers only: %q", spec)
		}
		part = append(part, n)
	}
	return part, nil
}
