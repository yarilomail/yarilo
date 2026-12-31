// Package search evaluates IMAP search criteria over a folder's messages, with
// the full-text index where it can answer: SEARCH and virtual mailboxes use it.
package search

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	ftsquery "github.com/yarilomail/yarilo/v2/internal/fts/query"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Options wires the full-text index in; with no Client every search scans.
type Options struct {
	Client ftsproto.Client
	// Chain matches the index service's language set, so a query expands
	// through every language indexing could have picked.
	Chain *language.MultiChain
	// AddMissing, ReadFallback, Timeout, Strict: see the FTS documentation.
	AddMissing   string
	ReadFallback bool
	Timeout      time.Duration
	Strict       bool
	// FirstIndexGrace bounds the wait for a mailbox with nothing indexed yet.
	FirstIndexGrace time.Duration
	// PollInterval and StallTimeout are fts_search_poll_interval_ms and
	// fts_search_stall_timeout_ms: how often a catch-up reads the status, and
	// how long a running pass may leave the checkpoint flat.
	PollInterval, StallTimeout time.Duration
	// Enabled gates searching only; indexing keeps running without it.
	Enabled bool
	// Protocol is the caller in the protocol label of the search metrics.
	Protocol string
}

// Indexed reports whether the full-text index answers searches at all.
func (o Options) Indexed() bool { return o.Client != nil && o.Chain != nil && o.Enabled }

var (
	// ErrStillIndexing: the index is behind the folder and no scan may stand in.
	ErrStillIndexing = errors.New("search: the mailbox is still being indexed")
	// ErrLookup: the index refused the query and no scan may stand in.
	ErrLookup = errors.New("search: the full-text lookup failed")
)

// Plan is what the index answered for one folder: the candidates, those it
// could only say maybe about, and the criteria left for the scan.
type Plan struct {
	Covered map[uint32]bool
	Verify  map[uint32]bool
	Rest    *imaplib.SearchCriteria
	// RestNeedsBody: what is left still reads the message, for sent dates.
	RestNeedsBody bool
	// Scores is the engine's own weight per uid, when it gave one.
	Scores map[uint32]float64
}

// NeedsBody reports whether the criteria read the message's bytes.
func NeedsBody(c *imaplib.SearchCriteria) bool {
	return len(c.Header) > 0 || len(c.Body) > 0 || len(c.Text) > 0 ||
		!c.SentSince.IsZero() || !c.SentBefore.IsZero() || nestedNeedsBody(c.Not, c.Or)
}

func nestedNeedsBody(not []imaplib.SearchCriteria, or [][2]imaplib.SearchCriteria) bool {
	for i := range not {
		if NeedsBody(&not[i]) {
			return true
		}
	}
	for i := range or {
		if NeedsBody(&or[i][0]) || NeedsBody(&or[i][1]) {
			return true
		}
	}
	return false
}

// TextOnTop reports whether the criteria carry text the index can answer: at
// the top level, none of it under NOT or OR, which keep the scan's semantics.
func TextOnTop(c *imaplib.SearchCriteria) bool {
	if len(c.Body) == 0 && len(c.Text) == 0 && len(c.Header) == 0 {
		return false
	}
	return !nestedNeedsBody(c.Not, c.Or)
}

// Query turns the top-level text into the engine query and strips it from the
// criteria. impossible: a text part expanded to nothing, so nothing can match.
func (o Options) Query(c *imaplib.SearchCriteria) (q fts.Query, rest *imaplib.SearchCriteria, restNeedsBody, impossible bool) {
	qc := ftsquery.Criteria{Body: c.Body, Text: c.Text}
	for _, h := range c.Header {
		qc.Header = append(qc.Header, ftsquery.Header{Key: h.Key, Value: h.Value})
	}
	q, impossible = ftsquery.Build(o.Chain, qc)
	stripped := *c
	stripped.Body, stripped.Text, stripped.Header = nil, nil, nil
	return q, &stripped, !stripped.SentSince.IsZero() || !stripped.SentBefore.IsZero(), impossible
}

// Plan asks the index for one folder's text. A nil plan means scan; an error
// means the folder cannot be searched now and no scan may stand in.
func (o Options) Plan(user string, mbox fts.MailboxRef, c *imaplib.SearchCriteria, msgs []*mailbox.MessageMeta) (*Plan, error) {
	if !o.Indexed() || !TextOnTop(c) {
		return nil, nil
	}
	q, rest, restNeedsBody, impossible := o.Query(c)
	if impossible {
		return &Plan{Covered: map[uint32]bool{}, Verify: map[uint32]bool{}, Rest: rest, RestNeedsBody: restNeedsBody}, nil
	}
	if scan, err := o.CatchUp(user, mbox, msgs); err != nil || scan {
		return nil, err
	}
	res, err := o.Client.Lookup(user, mbox, q)
	if err != nil {
		slog.Warn("search: fts lookup failed", "user", user, "folder", mbox.Name, "err", err)
		if o.ReadFallback {
			CountReadFallback(o.Protocol)
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %w", ErrLookup, err)
	}
	p := &Plan{
		Covered: make(map[uint32]bool, len(res.Definite)+len(res.Maybe)),
		Verify:  make(map[uint32]bool, len(res.Maybe)),
		Rest:    rest, RestNeedsBody: restNeedsBody,
	}
	for _, uid := range res.Definite {
		p.Covered[uid] = true
		if o.Strict {
			p.Verify[uid] = true
		}
	}
	for _, uid := range res.Maybe {
		p.Covered[uid] = true
		p.Verify[uid] = true
	}
	if len(res.Scores) > 0 {
		p.Scores = make(map[uint32]float64, len(res.Scores))
		for _, sc := range res.Scores {
			p.Scores[sc.UID] = sc.Value
		}
	}
	// Counts only, never the terms: whether the index had hits at all.
	slog.Debug("search: fts candidates", "user", user, "folder", mbox.Name,
		"definite", len(res.Definite), "maybe", len(res.Maybe))
	return p, nil
}

// CatchUp waits for an index behind the folder, after asking for it first.
// scan: give up and scan; an error: neither, the caller answers retry.
func (o Options) CatchUp(user string, mbox fts.MailboxRef, msgs []*mailbox.MessageMeta) (scan bool, err error) {
	if o.AddMissing == "" || len(msgs) == 0 {
		return false, nil
	}
	maxUID := msgs[len(msgs)-1].UID
	st, err := o.Client.Status(user, mbox)
	last := st.LastUID
	if err == nil && last >= maxUID {
		return false, nil
	}
	var serviceErr error
	var reason string
	if err != nil {
		serviceErr, reason = err, "status error"
		slog.Warn("search: fts status failed", "user", user, "err", err)
	} else if perr := o.Client.Prepend(user, mbox, maxUID); perr != nil {
		serviceErr, reason = perr, "prepend error"
		slog.Warn("search: fts prepend failed", "user", user, "err", perr)
	} else {
		var caughtUp bool
		caughtUp, reason, serviceErr = o.wait(user, mbox, last, maxUID)
		if caughtUp {
			return false, nil
		}
	}
	CountGaveUp(o.Protocol, reason)
	if o.ReadFallback {
		CountReadFallback(o.Protocol)
		return true, nil
	}
	if errors.Is(serviceErr, ftsproto.ErrUnavailable) {
		return false, serviceErr
	}
	return false, ErrStillIndexing
}

// wait polls the checkpoint until it reaches maxUID, stalls, or the timeout
// passes; a cold index is given its grace before a stall counts (#1379). Only
// a running pass stalls: a queued or deferred one has not had its turn, and a
// folder with no pass is asked for again (#3064).
func (o Options) wait(user string, mbox fts.MailboxRef, last, maxUID uint32) (bool, string, error) {
	timeout := o.Timeout
	deadline := time.Now().Add(timeout)
	stallPolls := StallPolls(o.StallTimeout, o.PollInterval)
	var turn Turn
	best, stalls, reason := last, 0, "timed out"
	cold := last == 0
	coldGrace := o.FirstIndexGrace
	if coldGrace > timeout {
		coldGrace = timeout
	}
	coldDeadline := time.Now().Add(coldGrace)
	began, start, job := time.Now(), last, "none"
	var serviceErr error
	for time.Now().Before(deadline) {
		time.Sleep(o.PollInterval)
		st, serr := o.Client.Status(user, mbox)
		if serr != nil {
			serviceErr, reason = serr, "status error"
			break
		}
		job = string(st.Job)
		cur := st.LastUID
		last = cur
		if cur >= maxUID {
			return true, "", nil
		}
		progressed := turn.Progressed(st.Progress)
		if cur > best {
			best, stalls, cold = cur, 0, false
			turn.Moved()
			continue
		}
		if progressed {
			stalls, cold = 0, false
			continue
		}
		if waiting, perr := turn.Waiting(o.Client, user, mbox, st.Job, maxUID); perr != nil {
			serviceErr, reason = perr, "prepend error"
			break
		} else if waiting {
			stalls = 0
			continue
		}
		if cold {
			if time.Now().After(coldDeadline) {
				reason = "first index did not start within the grace"
				break
			}
			continue
		}
		if stalls++; stalls >= stallPolls {
			reason = "no progress"
			break
		}
	}
	if cold && reason == "timed out" {
		reason = "first index not built within the timeout"
	}
	slog.Warn("search: fts catch-up giving up", "user", user, "folder", mbox.Name,
		"reason", reason, "indexed", last, "want", maxUID, "cold", cold,
		"job", job, "waited_ms", time.Since(began).Milliseconds(), "start", start)
	return false, reason, serviceErr
}

// Turn follows one catch-up's pass across the polls. A pass that has not had
// its turn yet, the first one or the one asked for again, is not a stall while
// it is queued or deferred; once it has run, or there is none, every flat
// poll counts. A missing pass is asked for once per move of the checkpoint
// (#3064).
type Turn struct {
	ran, asked bool
	seen       bool
	progress   uint32
}

// Progressed says the pass handled a message since the last poll: its
// progress moved, which is not a stall even while the checkpoint waits for a
// commit (#3092). The first poll only sets where progress stands.
func (t *Turn) Progressed(p uint32) bool {
	moved := t.seen && p > t.progress
	if !t.seen || p > t.progress {
		t.seen, t.progress = true, p
	}
	return moved
}

// Moved is called when the checkpoint moved: a pass is at work again.
func (t *Turn) Moved() { t.ran, t.asked = false, false }

// Waiting says a flat poll in state job is a pass waiting for its turn or committing, which
// is not a stall; it asks for a pass again the first time it finds none.
func (t *Turn) Waiting(c ftsproto.Client, user string, mbox fts.MailboxRef, job fts.JobState, maxUID uint32) (bool, error) {
	switch {
	case job == fts.JobCommitting:
		// The pass writes its batch; the whole-search timeout bounds a hung commit (#3111).
		t.ran = true
		return true, nil
	case job == fts.JobQueued || job == fts.JobDeferred:
		return !t.ran, nil
	case job == fts.JobIdle && !t.asked:
		t.ran, t.asked = false, true
		return false, c.Prepend(user, mbox, maxUID)
	}
	t.ran = true
	return false, nil
}

// StallPolls is how many flat polls of a running pass make the stall timeout,
// at least one.
func StallPolls(stall, poll time.Duration) int {
	if poll <= 0 || stall <= poll {
		return 1
	}
	return int((stall + poll - 1) / poll)
}

// Match decides one message; raw is its bytes when the criteria read them.
func Match(seqNum uint32, m *mailbox.MessageMeta, c *imaplib.SearchCriteria, raw []byte) bool {
	flags := make([]imaplib.Flag, 0, len(m.Flags)+len(m.Keywords))
	for _, f := range m.Flags {
		flags = append(flags, imaplib.Flag(f))
	}
	for _, k := range m.Keywords {
		flags = append(flags, imaplib.Flag(k))
	}
	return imapserver.MatchMessage(seqNum, imaplib.UID(m.UID), m.InternalDate, int64(m.RFC822Size()), flags, raw, c)
}

// Folder is the uids of msgs a rule keeps, with the index where it answers and
// the scan elsewhere; an empty rule keeps them all (nil).
func (o Options) Folder(box mailbox.Box, user string, f *mailbox.Folder, msgs []*mailbox.MessageMeta, rule string) (map[uint32]bool, error) {
	if strings.TrimSpace(rule) == "" {
		return nil, nil
	}
	c, err := imapserver.ParseSearchCriteria(rule)
	if err != nil {
		return nil, fmt.Errorf("search: rule %q: %w", rule, err)
	}
	plan := o.folderPlan(user, f, c, msgs)
	keep := make(map[uint32]bool, len(msgs))
	for i, m := range msgs {
		crit, needRaw := c, NeedsBody(c)
		if plan != nil {
			if !plan.Covered[m.UID] {
				continue
			}
			if !plan.Verify[m.UID] {
				crit, needRaw = plan.Rest, plan.RestNeedsBody
			}
		}
		var raw []byte
		if needRaw {
			raw = readRaw(box, f.Name, m)
		}
		if Match(uint32(i+1), m, crit, raw) {
			keep[m.UID] = true
		}
	}
	return keep, nil
}

// folderPlan asks the index for a rule's text over one folder, as one set; a
// folder it cannot answer for now is scanned, a rule having nobody to retry.
func (o Options) folderPlan(user string, f *mailbox.Folder, c *imaplib.SearchCriteria, msgs []*mailbox.MessageMeta) *Plan {
	if !o.Indexed() || !TextOnTop(c) {
		return nil
	}
	q, rest, restNeedsBody, impossible := o.Query(c)
	if impossible {
		return &Plan{Covered: map[uint32]bool{}, Verify: map[uint32]bool{}, Rest: rest, RestNeedsBody: restNeedsBody}
	}
	mbox := RefOf(f)
	if scan, err := o.CatchUp(user, mbox, msgs); err != nil || scan {
		if err != nil {
			CountReadFallback(o.Protocol)
		}
		return nil
	}
	res, err := o.Client.LookupIn(user, []fts.MailboxRef{mbox}, q)
	if err != nil {
		slog.Warn("search: rule lookup failed", "user", user, "folder", f.Name, "err", err)
		CountReadFallback(o.Protocol)
		return nil
	}
	p := &Plan{Covered: map[uint32]bool{}, Verify: map[uint32]bool{}, Rest: rest, RestNeedsBody: restNeedsBody}
	for _, h := range res.Definite {
		if h.Folder == mbox.GUID {
			p.Covered[h.UID] = true
			// fts_search_strict reads a definite hit too, as Plan does.
			if o.Strict {
				p.Verify[h.UID] = true
			}
		}
	}
	for _, h := range res.Maybe {
		if h.Folder == mbox.GUID {
			p.Covered[h.UID] = true
			p.Verify[h.UID] = true
		}
	}
	return p
}

// RefOf is a folder's identity on the wire to the index service.
func RefOf(f *mailbox.Folder) fts.MailboxRef {
	return fts.MailboxRef{Name: f.Name, GUID: mailbox.FormatObjectID(f.GUID), UIDValidity: f.UIDValidity}
}

func readRaw(box mailbox.Box, folder string, m *mailbox.MessageMeta) []byte {
	rc, err := box.OpenMessage(folder, m)
	if err != nil {
		return nil
	}
	defer rc.Close() //nolint:errcheck
	raw, _ := io.ReadAll(rc)
	return raw
}
