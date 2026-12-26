package search

import (
	"bytes"
	"time"

	imaplib "github.com/emersion/go-imap/v2"
	gomessage "github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type tri int

const (
	triNo tri = iota
	triYes
	triMaybe
)

// MayMatchIn reports whether any message of the folder can match: the
// folder keys decide it before the folder is opened, so a query naming one
// folder opens one. A nil guid is a folder not opened yet: MAILBOX-GUID
// cannot say no to it.
func (q *Query) MayMatchIn(name string, guid *[16]byte, sep byte) bool {
	g := ""
	if guid != nil {
		g = mailbox.FormatObjectID(*guid)
	}
	return q.root.folder(name, g, sep) != triNo
}

func (n *node) folder(name, guid string, sep byte) tri {
	switch n.kind {
	case nMailbox:
		return boolTri(mailbox.MatchPattern(name, n.str, sep))
	case nMailboxGUID:
		if guid == "" {
			return triMaybe
		}
		return boolTri(n.str == guid)
	case nAll:
		return triYes
	case nNot:
		switch n.kids[0].folder(name, guid, sep) {
		case triYes:
			return triNo
		case triNo:
			return triYes
		}
		return triMaybe
	case nAnd:
		out := triYes
		for _, k := range n.kids {
			switch k.folder(name, guid, sep) {
			case triNo:
				return triNo
			case triMaybe:
				out = triMaybe
			}
		}
		return out
	case nOr:
		out := triNo
		for _, k := range n.kids {
			switch k.folder(name, guid, sep) {
			case triYes:
				return triYes
			case triMaybe:
				out = triMaybe
			}
		}
		return out
	}
	return triMaybe
}

func boolTri(b bool) tri {
	if b {
		return triYes
	}
	return triNo
}

// FolderMatcher decides the messages of one folder.
type FolderMatcher struct {
	q     *Query
	name  string
	guid  string
	sep   byte
	plans map[*node]*Plan
}

// Matcher prepares the query over one folder: each IMAP key with text asks
// the index once for the folder, where the index answers, as SEARCH does.
func (o Options) Matcher(q *Query, user string, f *mailbox.Folder, msgs []*mailbox.MessageMeta, sep byte) *FolderMatcher {
	fm := &FolderMatcher{q: q, name: f.Name, guid: mailbox.FormatObjectID(f.GUID), sep: sep, plans: map[*node]*Plan{}}
	var walk func(n *node)
	walk = func(n *node) {
		if n.kind == nIMAP {
			if p := o.folderPlan(user, f, n.crit, msgs); p != nil {
				fm.plans[n] = p
			}
		}
		for _, k := range n.kids {
			walk(k)
		}
	}
	walk(q.root)
	return fm
}

// Message is one message as the matcher reads it: its sequence number in the
// folder, its record, its bytes, and when it was saved, the last two read only
// when a key needs them.
type Message struct {
	Seq   uint32
	Meta  *mailbox.MessageMeta
	Raw   func() ([]byte, error)
	Saved func() (time.Time, error)
}

// Match decides one message. An error is a message the matcher needed to read
// and could not: it did not match, and it was not looked at either.
func (fm *FolderMatcher) Match(m Message) (bool, error) {
	return fm.match(fm.q.root, m)
}

func (fm *FolderMatcher) match(n *node, m Message) (bool, error) {
	switch n.kind {
	case nAll:
		return true, nil
	case nAnd:
		for _, k := range n.kids {
			ok, err := fm.match(k, m)
			if err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	case nOr:
		for _, k := range n.kids {
			ok, err := fm.match(k, m)
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
		return false, nil
	case nNot:
		ok, err := fm.match(n.kids[0], m)
		return !ok, err
	case nMailbox:
		return mailbox.MatchPattern(fm.name, n.str, fm.sep), nil
	case nMailboxGUID:
		return n.str == fm.guid, nil
	case nGUID:
		return n.str == mailbox.FormatObjectID(m.Meta.GUID), nil
	case nRealUID:
		// A virtual folder's record names the message it stands for; every
		// other record is its own.
		uid := m.Meta.UID
		if m.Meta.VirtualBacking != 0 {
			uid = m.Meta.VirtualRealUID
		}
		return n.uids.Contains(imaplib.UID(uid)), nil
	case nSize:
		size := int64(m.Meta.RFC822Size())
		if n.larger {
			return size > n.n, nil
		}
		return size < n.n, nil
	case nSaveDateSupported:
		// Every store answers a save date: its record's, or its file's
		// change time.
		_, err := m.Saved()
		return err == nil, err
	case nDate:
		return fm.matchDate(n, m)
	case nIMAP:
		return fm.matchIMAP(n, m)
	}
	return false, nil
}

func (fm *FolderMatcher) matchIMAP(n *node, m Message) (bool, error) {
	crit, needRaw := n.crit, NeedsBody(n.crit)
	if p := fm.plans[n]; p != nil {
		if !p.Covered[m.Meta.UID] {
			return false, nil
		}
		if !p.Verify[m.Meta.UID] {
			crit, needRaw = p.Rest, p.RestNeedsBody
		}
	}
	var raw []byte
	if needRaw {
		var err error
		if raw, err = m.Raw(); err != nil {
			return false, err
		}
	}
	if !Match(m.Seq, m.Meta, crit, raw) {
		return false, nil
	}
	// MODSEQ is compared at message level, as IMAP SEARCH does.
	if crit.ModSeq != nil && m.Meta.ModSeq < crit.ModSeq.ModSeq {
		return false, nil
	}
	return true, nil
}

func (fm *FolderMatcher) matchDate(n *node, m Message) (bool, error) {
	var t time.Time
	switch n.field {
	case dateReceived:
		t = m.Meta.InternalDate
	case dateSaved:
		var err error
		if t, err = m.Saved(); err != nil {
			return false, err
		}
	case dateSent:
		raw, err := m.Raw()
		if err != nil {
			return false, err
		}
		var ok bool
		if t, ok = SentDate(raw); !ok {
			return false, nil
		}
	}
	return compareDate(t, n), nil
}

func compareDate(t time.Time, n *node) bool {
	at := n.at
	if n.day {
		t = time.Date(t.UTC().Year(), t.UTC().Month(), t.UTC().Day(), 0, 0, 0, 0, time.UTC)
		at = time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
	}
	switch n.op {
	case opBefore:
		return t.Before(at)
	case opSince:
		return !t.Before(at)
	}
	return !t.Before(at) && t.Before(at.Add(24*time.Hour))
}

// SentDate is the message's Date header, read as IMAP SEARCH reads it.
func SentDate(raw []byte) (time.Time, bool) {
	e, err := gomessage.Read(bytes.NewReader(raw))
	if err != nil && !gomessage.IsUnknownCharset(err) {
		return time.Time{}, false
	}
	h := mail.Header{Header: e.Header}
	t, err := h.Date()
	return t, err == nil && !t.IsZero()
}
