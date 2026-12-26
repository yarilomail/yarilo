package search

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mboxenc"
)

// Query is an operator's query over a user's folders: the IMAP SEARCH keys,
// each read as IMAP SEARCH reads it, and the keys that choose folders and
// messages across them (MAILBOX, MAILBOX-GUID, GUID, the save dates,
// OLDESTONLY), with dates and sizes also in the forms a person types.
type Query struct {
	root *node
	// OldestOnly stops a folder's walk at its first message that does not
	// match, as for a purge by age that walks from the oldest.
	OldestOnly bool
}

type nodeKind int

const (
	nAll nodeKind = iota
	nAnd
	nOr
	nNot
	nIMAP
	nMailbox
	nMailboxGUID
	nGUID
	nDate
	nSize
	nSaveDateSupported
	nRealUID
)

type dateField int

const (
	dateReceived dateField = iota
	dateSent
	dateSaved
)

type dateOp int

const (
	opBefore dateOp = iota
	opOn
	opSince
)

type node struct {
	kind nodeKind
	kids []*node
	crit *imaplib.SearchCriteria
	str  string
	// A date: which one, how it compares, and to what. day compares calendar
	// days, as an IMAP date does; otherwise the instant itself.
	field dateField
	op    dateOp
	at    time.Time
	day   bool
	// A size: larger than, or smaller than, n octets.
	larger bool
	n      int64
	// X-REAL-UID: the uids in the folder a virtual record stands for.
	uids imaplib.UIDSet
}

type token struct {
	s      string
	quoted bool
}

// ParseQuery reads a query; now is the instant an interval ("30d") counts back
// from. A refusal names the token it stopped at.
func ParseQuery(text string, now time.Time) (*Query, error) {
	toks, err := tokenize(text)
	if err != nil {
		return nil, err
	}
	if len(toks) == 0 {
		return nil, errors.New("search: the query is empty")
	}
	p := &parser{toks: toks, now: now, q: &Query{}}
	root, err := p.list(false)
	if err != nil {
		return nil, err
	}
	p.q.root = root
	return p.q, nil
}

func tokenize(text string) ([]token, error) {
	var out []token
	i := 0
	for i < len(text) {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case c == '(' || c == ')':
			out = append(out, token{s: string(c)})
			i++
		case c == '"':
			var b strings.Builder
			i++
			closed := false
			for i < len(text) {
				if text[i] == '\\' && i+1 < len(text) {
					b.WriteByte(text[i+1])
					i += 2
					continue
				}
				if text[i] == '"' {
					closed = true
					i++
					break
				}
				b.WriteByte(text[i])
				i++
			}
			if !closed {
				return nil, errors.New("search: a quoted string is not closed")
			}
			out = append(out, token{s: b.String(), quoted: true})
		default:
			j := i
			for j < len(text) && !strings.ContainsRune(" \t\r\n()\"", rune(text[j])) {
				j++
			}
			out = append(out, token{s: text[i:j]})
			i = j
		}
	}
	return out, nil
}

type parser struct {
	toks []token
	pos  int
	now  time.Time
	q    *Query
}

func (p *parser) peek() (token, bool) {
	if p.pos >= len(p.toks) {
		return token{}, false
	}
	return p.toks[p.pos], true
}

func (p *parser) arg(key string) (token, error) {
	t, ok := p.peek()
	if !ok || (!t.quoted && (t.s == "(" || t.s == ")")) {
		return token{}, fmt.Errorf("search: %s needs a value", key)
	}
	p.pos++
	return t, nil
}

// list reads keys up to the end or a ")". An OR anywhere in a list makes the
// whole list an OR of its keys, as the reference reads it: "a OR b" and the
// IMAP "OR a b" are the same.
func (p *parser) list(inParen bool) (*node, error) {
	var kids []*node
	or := false
	for {
		t, ok := p.peek()
		if !ok {
			if inParen {
				return nil, errors.New("search: a \"(\" is not closed")
			}
			break
		}
		if !t.quoted && t.s == ")" {
			if !inParen {
				return nil, errors.New("search: a \")\" closes nothing")
			}
			p.pos++
			break
		}
		if !t.quoted && strings.EqualFold(t.s, "OR") {
			p.pos++
			if next, ok := p.peek(); !ok || (!next.quoted && next.s == ")") {
				return nil, errors.New("search: OR needs a key after it")
			}
			or = true
			continue
		}
		k, err := p.key()
		if err != nil {
			return nil, err
		}
		kids = append(kids, k)
	}
	switch {
	case len(kids) == 0:
		return nil, errors.New("search: \"()\" holds no key")
	case or:
		return &node{kind: nOr, kids: kids}, nil
	case len(kids) == 1:
		return kids[0], nil
	}
	return &node{kind: nAnd, kids: kids}, nil
}

// The IMAP keys by how many values follow them, read by the IMAP parser so a
// key means here what it means in IMAP SEARCH.
var (
	imapNoArg = map[string]bool{
		"ANSWERED": true, "DELETED": true, "DRAFT": true, "FLAGGED": true, "RECENT": true, "SEEN": true,
		"UNANSWERED": true, "UNDELETED": true, "UNDRAFT": true, "UNFLAGGED": true, "UNSEEN": true,
		"NEW": true, "OLD": true,
	}
	imapAtomArg   = map[string]bool{"UID": true, "KEYWORD": true, "UNKEYWORD": true}
	imapStringArg = map[string]bool{"BCC": true, "CC": true, "FROM": true, "SUBJECT": true, "TO": true, "BODY": true, "TEXT": true}
)

// unofferedKeys are the reference's keys IMAP SEARCH here does not read
// either, so a query cannot mean by them what a session would.
var unofferedKeys = map[string]string{
	"FUZZY":    "IMAP SEARCH here announces no SEARCH=FUZZY (RFC 6203) and matches every key exactly",
	"MIMEPART": "IMAP SEARCH here has no search by MIME part, the reference's own extension",
	"INTHREAD": "IMAP SEARCH here has no INTHREAD; threads are read by THREAD and the thread id",
}

var dateKeys = map[string]struct {
	field dateField
	op    dateOp
	imap  string
}{
	"BEFORE": {dateReceived, opBefore, "BEFORE"}, "ON": {dateReceived, opOn, "ON"}, "SINCE": {dateReceived, opSince, "SINCE"},
	"SENTBEFORE": {dateSent, opBefore, "SENTBEFORE"}, "SENTON": {dateSent, opOn, "SENTON"}, "SENTSINCE": {dateSent, opSince, "SENTSINCE"},
	"SAVEDBEFORE": {dateSaved, opBefore, ""}, "SAVEDON": {dateSaved, opOn, ""}, "SAVEDSINCE": {dateSaved, opSince, ""},
	"X-SAVEDBEFORE": {dateSaved, opBefore, ""}, "X-SAVEDON": {dateSaved, opOn, ""}, "X-SAVEDSINCE": {dateSaved, opSince, ""},
}

func (p *parser) key() (*node, error) {
	t, _ := p.peek()
	p.pos++
	if !t.quoted && t.s == "(" {
		return p.list(true)
	}
	if t.quoted {
		return nil, fmt.Errorf("search: %q stands where a key is expected", t.s)
	}
	up := strings.ToUpper(t.s)
	switch up {
	case "ALL":
		return &node{kind: nAll}, nil
	case "NOT":
		if _, ok := p.peek(); !ok {
			return nil, errors.New("search: NOT needs a key after it")
		}
		k, err := p.key()
		if err != nil {
			return nil, err
		}
		return &node{kind: nNot, kids: []*node{k}}, nil
	case "OLDESTONLY":
		p.q.OldestOnly = true
		return &node{kind: nAll, str: "OLDESTONLY"}, nil
	case "SAVEDATESUPPORTED":
		return &node{kind: nSaveDateSupported}, nil
	case "MAILBOX":
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		if !utf8.ValidString(v.s) {
			return nil, fmt.Errorf("search: the folder name %q is not valid UTF-8", v.s)
		}
		return &node{kind: nMailbox, str: v.s}, nil
	case "X-MAILBOX":
		// The IMAP form: a pattern always, its name in modified UTF-7.
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		name, err := mboxenc.FromModUTF7(v.s)
		if err != nil {
			return nil, fmt.Errorf("search: X-MAILBOX %q is not modified UTF-7", v.s)
		}
		return &node{kind: nMailbox, str: name}, nil
	case "MAILBOX-GUID", "GUID", "X-GUID":
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		kind := nGUID
		if up == "MAILBOX-GUID" {
			kind = nMailboxGUID
		}
		return &node{kind: kind, str: strings.ToLower(v.s)}, nil
	case "OLDER", "YOUNGER":
		// RFC 5032: seconds back from now against the received date, OLDER
		// taking the instant itself too.
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		n, err := strconv.ParseUint(v.s, 10, 32)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("search: %s %q is not a positive number of seconds", up, v.s)
		}
		at := p.now.Add(-time.Duration(n) * time.Second)
		if up == "OLDER" {
			return &node{kind: nDate, field: dateReceived, op: opBefore, at: at.Add(time.Second)}, nil
		}
		return &node{kind: nDate, field: dateReceived, op: opSince, at: at}, nil
	case "X-REAL-UID":
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		c, err := imapserver.ParseSearchCriteria("UID " + v.s)
		if err != nil || len(c.UID) != 1 {
			return nil, fmt.Errorf("search: X-REAL-UID %q is not a UID set", v.s)
		}
		return &node{kind: nRealUID, uids: c.UID[0]}, nil
	case "LARGER", "SMALLER":
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		n, err := parseSize(v.s)
		if err != nil {
			return nil, fmt.Errorf("search: %s %q: %w", up, v.s, err)
		}
		return &node{kind: nSize, larger: up == "LARGER", n: n}, nil
	case "HEADER":
		name, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		val, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		return imapLeaf(up + " " + imapQuote(name.s) + " " + imapQuote(val.s))
	case "MODSEQ":
		first, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		if !first.quoted {
			return imapLeaf(up + " " + first.s)
		}
		attr, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		val, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		return imapLeaf(up + " " + imapQuote(first.s) + " " + attr.s + " " + val.s)
	case "$":
		return nil, errors.New("search: $ names a saved search result, and this command keeps none")
	case "FUZZY", "MIMEPART", "INTHREAD":
		return nil, fmt.Errorf("search: %s is not offered: %s", up, unofferedKeys[up])
	}
	if d, ok := dateKeys[up]; ok {
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		at, day, ok := parseHumanDate(v.s, p.now)
		if !ok {
			return nil, fmt.Errorf("search: %s %q is not a date", up, v.s)
		}
		if day && d.imap != "" {
			// The IMAP form of a received or sent date: IMAP SEARCH's own key.
			return imapLeaf(d.imap + " " + at.Format("2-Jan-2006"))
		}
		return &node{kind: nDate, field: d.field, op: d.op, at: at, day: day}, nil
	}
	switch {
	case imapNoArg[up]:
		return imapLeaf(up)
	case imapAtomArg[up]:
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		return imapLeaf(up + " " + v.s)
	case imapStringArg[up]:
		v, err := p.arg(up)
		if err != nil {
			return nil, err
		}
		return imapLeaf(up + " " + imapQuote(v.s))
	}
	// A sequence set, or a key nobody knows.
	n, err := imapLeaf(t.s)
	if err != nil {
		return nil, fmt.Errorf("search: unknown search key %q", t.s)
	}
	return n, nil
}

func imapLeaf(text string) (*node, error) {
	c, err := imapserver.ParseSearchCriteria(text)
	if err != nil {
		return nil, fmt.Errorf("search: %s: %w", text, err)
	}
	return &node{kind: nIMAP, crit: c}, nil
}

// imapQuote writes s as an IMAP quoted string.
func imapQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		if s[i] == '"' || s[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('"')
	return b.String()
}

var (
	isoDay   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	digits   = regexp.MustCompile(`^\d+$`)
	interval = regexp.MustCompile(`^(\d+)\s*([a-zA-Z]+)$`)
)

var intervalUnits = map[string]time.Duration{
	"s": time.Second, "sec": time.Second, "secs": time.Second, "second": time.Second, "seconds": time.Second,
	"m": time.Minute, "min": time.Minute, "mins": time.Minute, "minute": time.Minute, "minutes": time.Minute,
	"h": time.Hour, "hour": time.Hour, "hours": time.Hour,
	"d": 24 * time.Hour, "day": 24 * time.Hour, "days": 24 * time.Hour,
	"w": 7 * 24 * time.Hour, "week": 7 * 24 * time.Hour, "weeks": 7 * 24 * time.Hour,
}

// parseHumanDate reads a date as the reference does: YYYY-MM-DD (midnight
// UTC), an IMAP date (a calendar day), an IMAP date-time, a unix time, or an
// interval back from now. day reports the IMAP date, compared by day.
func parseHumanDate(s string, now time.Time) (at time.Time, day, ok bool) {
	switch {
	case isoDay.MatchString(s):
		t, err := time.Parse("2006-01-02", s)
		return t, false, err == nil
	case digits.MatchString(s):
		n, err := strconv.ParseInt(s, 10, 64)
		return time.Unix(n, 0).UTC(), false, err == nil
	}
	if t, err := time.Parse("2-Jan-2006", s); err == nil {
		return t, true, true
	}
	if t, err := time.Parse("2-Jan-2006 15:04:05 -0700", s); err == nil {
		return t, false, true
	}
	if m := interval.FindStringSubmatch(s); m != nil {
		unit, known := intervalUnits[strings.ToLower(m[2])]
		n, err := strconv.ParseInt(m[1], 10, 64)
		if known && err == nil {
			return now.Add(-time.Duration(n) * unit), false, true
		}
	}
	return time.Time{}, false, false
}

var sizeForm = regexp.MustCompile(`^(\d+)\s*([kKmMgGtT]?)(i?[bB])?$`)

// parseSize reads octets, with k, M, G or T as powers of 1024, as the
// reference does.
func parseSize(s string) (int64, error) {
	m := sizeForm.FindStringSubmatch(s)
	if m == nil {
		return 0, errors.New("not a size")
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, errors.New("not a size")
	}
	shift := map[string]uint{"": 0, "k": 10, "m": 20, "g": 30, "t": 40}[strings.ToLower(m[2])]
	if n > (1<<62)>>shift {
		return 0, errors.New("too large")
	}
	return n << shift, nil
}
