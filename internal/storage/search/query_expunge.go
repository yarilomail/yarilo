package search

import "errors"

// The two refusals of an expunge by a query, as the reference words them: an
// expunge that reaches a folder nobody named, or that takes every message of
// a folder because only the folder was named, is the accident they stop.
var (
	ErrExpungeNoFolder   = errors.New("search: every branch of the query must name a folder with MAILBOX or MAILBOX-GUID")
	ErrExpungeOnlyFolder = errors.New("search: every branch of the query names only folders; add ALL to expunge everything in them")
)

// CheckExpunge refuses a query an expunge must not run: one in which some
// branch names no folder, or one in which some branch names nothing but
// folders.
func (q *Query) CheckExpunge() error {
	if !namesFolder(q.root) {
		return ErrExpungeNoFolder
	}
	if !namesMessages(q.root) {
		return ErrExpungeOnlyFolder
	}
	return nil
}

// namesFolder reports whether every way n can match goes through a folder key:
// one in an AND is enough, every branch of an OR needs its own. A negated
// folder key names the folders it leaves out, not the one it expunges.
func namesFolder(n *node) bool {
	switch n.kind {
	case nMailbox, nMailboxGUID:
		return true
	case nAnd:
		for _, k := range n.kids {
			if namesFolder(k) {
				return true
			}
		}
		return false
	case nOr:
		for _, k := range n.kids {
			if !namesFolder(k) {
				return false
			}
		}
		return true
	}
	return false
}

// namesMessages reports whether every way n can match also says which
// messages: any key but a folder key, a negated one or OLDESTONLY.
func namesMessages(n *node) bool {
	switch n.kind {
	case nMailbox, nMailboxGUID:
		return false
	case nAll:
		return n.str != "OLDESTONLY"
	case nNot:
		k := n.kids[0]
		return k.kind != nMailbox && k.kind != nMailboxGUID
	case nAnd:
		for _, k := range n.kids {
			if namesMessages(k) {
				return true
			}
		}
		return false
	case nOr:
		for _, k := range n.kids {
			if !namesMessages(k) {
				return false
			}
		}
		return true
	}
	return true
}
