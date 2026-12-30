package jmap

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-message"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	ftsquery "github.com/yarilomail/yarilo/v2/internal/fts/query"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// FTS wires full-text search into Email/query. A nil Client leaves the
// index-only evaluator, which refuses text conditions by name rather than
// answering them wrongly.
type FTS struct {
	Client ftsproto.Client
	// Chain must be the same set the yarilo-fts service indexes with, for the
	// same reason as on the IMAP side: query expansion has to cover every
	// language indexing could have picked.
	Chain *language.MultiChain
	// MaxConns mirrors fts_max_conns. One request takes at most half of it, so
	// a second request always has connections left (see requestConcurrency).
	MaxConns int
	// MaxFolders is jmap_max_query_folders.
	MaxFolders int
	// AddMissing and Timeout mirror fts_search_add_missing and fts_timeout:
	// whether a lagging folder is queued for priority indexing, and how long a
	// query waits for it before answering "retry".
	AddMissing string
	Timeout    time.Duration
	// ReadFallback mirrors fts_search_read_fallback: a folder the service
	// cannot answer is searched by reading headers when the filter needs no
	// more than headers, as IMAP scans (#2480).
	ReadFallback bool
	// PollInterval and StallTimeout are fts_search_poll_interval_ms and
	// fts_search_stall_timeout_ms, as for IMAP.
	PollInterval, StallTimeout time.Duration
}

// errIndexLagging and errPoolBusy are transient: the client should retry rather
// than conclude the mail is not there, so they answer serverUnavailable while
// a lookup the service refused answers serverFail.
var (
	errIndexLagging = errors.New("jmap: full-text index is catching up")
	errPoolBusy     = errors.New("jmap: no free connection to the full-text service")
)

// errFolderWithoutGUID is a server condition, not a bad request: the client
// named nothing wrong and cannot narrow inMailbox to avoid a folder whose
// identity it cannot see.
type errFolderWithoutGUID struct{ folder string }

func (e *errFolderWithoutGUID) Error() string {
	return fmt.Sprintf("jmap: folder %q has no GUID, so it cannot be searched", e.folder)
}

// requestConcurrency is how many folders one request looks up at once. Half the
// pool, so two concurrent requests cannot starve each other into the transient
// refusal above -- the pool bounds what the service takes, this bounds what one
// request may take of it.
func (f *FTS) requestConcurrency() int {
	if f.MaxConns/2 > 1 {
		return f.MaxConns / 2
	}
	return 1
}

// ftsEvaluator answers the conditions the index cannot, by asking yarilo-fts
// per folder. It composes with indexEvaluator rather than replacing it: every
// non-text condition is still answered from message metadata.
type ftsEvaluator struct {
	indexEvaluator
	fts  *FTS
	user string
	box  mailbox.UserMailbox
	mbox mailbox.Box

	// deadline bounds the whole request's waiting, not each folder's: with a
	// fan-out the size of the ceiling, a per-folder budget would multiply into
	// minutes with the client holding the line and half the pool held.
	deadline time.Time

	mu sync.Mutex
	// byFolder is what prepare resolved, per folder id.
	byFolder map[uint64]*folderMatches
}

// startRequest opens the shared waiting budget for one query.
func (e *ftsEvaluator) startRequest() {
	timeout := e.fts.Timeout
	e.deadline = time.Now().Add(timeout)
}

// folderMatches is one folder's lookup outcome. verify holds the UIDs the
// engine could only over-approximate; they are confirmed against the message
// before they reach a response, which is the invariant IMAP holds too.
type folderMatches struct {
	// headerScan answers the folder from each message's header (#2480).
	headerScan bool
	covered    map[uint32]bool
	verify     map[uint32]bool
	// terms is what a verified UID is checked against.
	terms []verifyTerm
}

// verifyTerm is one condition in the form the confirmation uses: where the
// string may appear, and the string itself. A condition matches when ANY of
// its places contains it -- "text" spans the address headers, the subject and
// the body (RFC 8621 §4.4.1), so confirming it against the body alone would
// drop a message whose only hit is in the subject.
type verifyTerm struct {
	headers []string
	body    bool
	want    string
}

// textHeaders are the header fields the "text" condition covers besides the
// body, per RFC 8621 §4.4.1.
var textHeaders = []string{"from", "to", "cc", "bcc", "subject"}

func (s *Server) newFTSEvaluator(h *userHandle) *ftsEvaluator {
	return &ftsEvaluator{
		fts:      s.opts.FTS,
		user:     h.info.Username,
		box:      h.box,
		mbox:     h.mbox,
		byFolder: map[uint64]*folderMatches{},
	}
}

// unsupported: nothing. Every text condition is answerable now, which is the
// whole point of this evaluator.
func (e *ftsEvaluator) unsupported(*jmapcore.EmailFilter) []string { return nil }

// prepare looks one folder up. It runs once per folder, and the query runs
// several of them at once (see prepareScope).
func (e *ftsEvaluator) prepare(ctx context.Context, h *userHandle, sf scopeFolder, f *jmapcore.EmailFilter) error {
	err := e.lookupFolder(ctx, h, sf, f)
	if err == nil || ctx.Err() != nil || !e.fts.ReadFallback || len(headerEvaluator{}.unsupported(f)) > 0 {
		return err
	}
	slog.Warn("jmap: fts cannot answer, reading headers instead", "user", e.user, "folder", sf.name, "err", err)
	search.CountReadFallback("jmap")
	e.store(sf.id, &folderMatches{headerScan: true})
	return nil
}

func (e *ftsEvaluator) lookupFolder(ctx context.Context, h *userHandle, sf scopeFolder, f *jmapcore.EmailFilter) error {
	terms := f.TextConditions()
	if len(terms) == 0 {
		return nil
	}
	// Nobody is waiting any more, or a sibling folder has already decided the
	// answer: neither is worth a lock and a round trip.
	if err := ctx.Err(); err != nil {
		return err
	}
	if sf.guid == "" {
		return &errFolderWithoutGUID{folder: sf.name}
	}
	if err := e.catchUp(ctx, h, sf); err != nil {
		return err
	}
	query, verify, impossible := e.buildQuery(f)
	if impossible {
		// A condition whose every token expanded to nothing can never match:
		// stopwords were never indexed. That is a definite answer, so it does
		// not consult the service at all.
		//
		// Said out loud, because from outside it is indistinguishable from a
		// query that ran and found nothing: no FTS line, no hits, no error
		// (#1279). A term that expands to nothing is usually a stopword, a
		// token past the tokenizer's length cap, or a chain configured
		// differently from the one that indexed.
		slog.Info("jmap: query expanded to nothing, answering without consulting fts",
			"user", e.user, "folder", sf.name, "conditions", terms)
		e.store(sf.id, &folderMatches{covered: map[uint32]bool{}})
		return nil
	}

	res, err := e.fts.Client.Lookup(e.user, fts.MailboxRef{
		GUID: sf.guid, Name: sf.name, UIDValidity: sf.uidValidity,
	}, query)
	if err != nil {
		if errors.Is(err, ftsproto.ErrPoolExhausted) {
			return errPoolBusy
		}
		return fmt.Errorf("jmap: fts lookup %q: %w", sf.name, err)
	}

	fm := &folderMatches{
		covered: make(map[uint32]bool, len(res.Definite)+len(res.Maybe)),
		verify:  make(map[uint32]bool, len(res.Maybe)),
		terms:   verify,
	}
	for _, uid := range res.Definite {
		fm.covered[uid] = true
	}
	for _, uid := range res.Maybe {
		fm.covered[uid] = true
		fm.verify[uid] = true
	}
	slog.Debug("jmap: fts candidates", "user", e.user, "folder", sf.name,
		"definite", len(res.Definite), "maybe", len(res.Maybe))
	e.store(sf.id, fm)
	return nil
}

// catchUp waits for a lagging folder rather than searching a stale index. Short
// of the header fallback in prepare, the only honest ending is "retry" -- a
// result computed from a half-indexed folder would be missing mail and say
// nothing about it.
func (e *ftsEvaluator) catchUp(ctx context.Context, h *userHandle, sf scopeFolder) error {
	reason, err := e.waitForIndex(ctx, h, sf)
	if reason != "" {
		search.CountGaveUp("jmap", reason)
	}
	return err
}

// waitForIndex is catchUp, with the reason it gave up; "" when it did not.
func (e *ftsEvaluator) waitForIndex(ctx context.Context, h *userHandle, sf scopeFolder) (string, error) {
	metas, err := h.mbox.Messages(sf.id, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(metas) == 0 {
		return "", nil
	}
	maxUID := metas[len(metas)-1].UID
	mbox := fts.MailboxRef{GUID: sf.guid, Name: sf.name, UIDValidity: sf.uidValidity}

	st, err := e.fts.Client.Status(e.user, mbox)
	last := st.LastUID
	if err == nil && last >= maxUID {
		return "", nil
	}
	if err != nil {
		return "status error", fmt.Errorf("jmap: fts status %q: %w", sf.name, err)
	}
	// Queuing the folder needs the knob; noticing that the index is behind does
	// not. Without it there is nothing to wait for, so the query says so at
	// once instead of searching a folder it knows is half-indexed.
	if e.fts.AddMissing == "" {
		slog.Warn("jmap: fts index behind and fts_search_add_missing is unset",
			"user", e.user, "folder", sf.name, "indexed", last, "want", maxUID)
		return "add missing unset", errIndexLagging
	}
	if perr := e.fts.Client.Prepend(e.user, mbox, maxUID); perr != nil {
		return "prepend error", fmt.Errorf("jmap: fts prepend %q: %w", sf.name, perr)
	}
	// Give up early when a running pass leaves the checkpoint flat, as IMAP
	// does (#629); a pass that has not had its turn is waited for (#3064).
	stallPolls := search.StallPolls(e.fts.StallTimeout, e.fts.PollInterval)
	var turn search.Turn
	best, stalls := last, 0
	for time.Now().Before(e.deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(e.fts.PollInterval):
		}
		st, serr := e.fts.Client.Status(e.user, mbox)
		if serr != nil {
			return "status error", fmt.Errorf("jmap: fts status %q: %w", sf.name, serr)
		}
		cur := st.LastUID
		if cur >= maxUID {
			return "", nil
		}
		progressed := turn.Progressed(st.Progress)
		if cur > best {
			best, stalls = cur, 0
			turn.Moved()
			continue
		}
		if progressed {
			stalls = 0
			continue
		}
		if waiting, perr := turn.Waiting(e.fts.Client, e.user, mbox, st.Job, maxUID); perr != nil {
			return "prepend error", fmt.Errorf("jmap: fts prepend %q: %w", sf.name, perr)
		} else if waiting {
			stalls = 0
			continue
		}
		if stalls++; stalls >= stallPolls {
			slog.Warn("jmap: fts index is not advancing, not waiting out the budget",
				"user", e.user, "folder", sf.name, "indexed", cur, "want", maxUID)
			return "no progress", errIndexLagging
		}
	}
	slog.Warn("jmap: fts index still behind, asking the client to retry",
		"user", e.user, "folder", sf.name, "indexed", last, "want", maxUID)
	return "timed out", errIndexLagging
}

func (e *ftsEvaluator) store(id uint64, fm *folderMatches) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.byFolder[id] = fm
}

func (e *ftsEvaluator) matches(id uint64) (*folderMatches, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fm, ok := e.byFolder[id]
	return fm, ok
}

// match answers a message: the index conditions as before, plus membership in
// what the lookup returned. A UID the engine could only guess at is confirmed
// against the message itself first.
func (e *ftsEvaluator) match(m *mailbox.MessageMeta, sf scopeFolder, scope *queryScope, f *jmapcore.EmailFilter) bool {
	if !e.indexEvaluator.match(m, sf, scope, f) {
		return false
	}
	fm, ok := e.matches(sf.id)
	if !ok {
		return true // no text condition in this filter
	}
	if fm.headerScan {
		return headerEvaluator{mbox: e.mbox}.match(m, sf, scope, f)
	}
	if !fm.covered[m.UID] {
		return false
	}
	if !fm.verify[m.UID] {
		return true
	}
	return e.confirm(sf, m, fm.terms)
}

// confirm re-checks an over-approximated hit against the message. It uses the
// same substring semantics IMAP SEARCH does, so both surfaces agree on what a
// match is; a message that cannot be read does not match, since claiming a hit
// nobody can verify is the failure this exists to prevent.
func (e *ftsEvaluator) confirm(sf scopeFolder, m *mailbox.MessageMeta, terms []verifyTerm) bool {
	if len(terms) == 0 {
		return true
	}
	hdr, body, err := e.readMessage(sf, m)
	if err != nil {
		slog.Warn("jmap: cannot verify a full-text candidate", "folder", sf.name, "uid", m.UID, "err", err)
		return false
	}
	for _, t := range terms {
		if !t.matches(hdr, body) {
			return false
		}
	}
	return true
}

// matches reports whether the condition is satisfied anywhere it may appear.
// Header values are decoded first: the index matched the decoded form, and the
// client sent what it reads, so comparing against a raw encoded word would
// reject the hit the engine legitimately proposed.
func (t verifyTerm) matches(hdr message.Header, body string) bool {
	want := strings.ToLower(t.want)
	if t.body && strings.Contains(strings.ToLower(body), want) {
		return true
	}
	for _, name := range t.headers {
		if strings.Contains(strings.ToLower(decodeWord(hdr.Get(name))), want) {
			return true
		}
	}
	return false
}

// readMessage returns the header and every text part's decoded body joined,
// which is what a condition is confirmed against: a hit may be anywhere the
// index looked.
func (e *ftsEvaluator) readMessage(sf scopeFolder, m *mailbox.MessageMeta) (message.Header, string, error) {
	hdr, parts, err := e.readParts(sf, m)
	if err != nil {
		return message.Header{}, "", err
	}
	var text strings.Builder
	for _, p := range parts {
		if strings.HasPrefix(p.mediaType, "text/") {
			text.WriteString(p.body)
			text.WriteString("\n")
		}
	}
	return hdr, text.String(), nil
}

func (e *ftsEvaluator) readParts(sf scopeFolder, m *mailbox.MessageMeta) (message.Header, []walkedPart, error) {
	rc, err := e.mbox.OpenMessage(sf.name, m)
	if err != nil {
		return message.Header{}, nil, err
	}
	defer rc.Close() //nolint:errcheck
	entity, err := message.Read(rc)
	if err != nil && entity == nil {
		return message.Header{}, nil, err
	}
	return entity.Header, collectParts(entity, "", nil), nil
}

// buildQuery converts the filter's text conditions into the engine query, and
// returns what a verified hit must be re-checked against.
func (e *ftsEvaluator) buildQuery(f *jmapcore.EmailFilter) (fts.Query, []verifyTerm, bool) {
	var c ftsquery.Criteria
	var verify []verifyTerm
	if v := deref(f.Text); v != "" {
		c.Text = append(c.Text, v)
		verify = append(verify, verifyTerm{headers: textHeaders, body: true, want: v})
	}
	if v := deref(f.Body); v != "" {
		c.Body = append(c.Body, v)
		verify = append(verify, verifyTerm{body: true, want: v})
	}
	for _, h := range []struct {
		name  string
		value *string
	}{{"subject", f.Subject}, {"from", f.From}, {"to", f.To}, {"cc", f.Cc}, {"bcc", f.Bcc}} {
		if v := deref(h.value); v != "" {
			c.Header = append(c.Header, ftsquery.Header{Key: h.name, Value: v})
			verify = append(verify, verifyTerm{headers: []string{h.name}, want: v})
		}
	}
	if len(f.Header) > 0 {
		// One element, or an empty value, asks only that the field exist
		// (RFC 8621 §4.4.1): contains "" holds for any header present.
		name, value := strings.ToLower(f.Header[0]), ""
		if len(f.Header) > 1 {
			value = f.Header[1]
		}
		c.Header = append(c.Header, ftsquery.Header{Key: name, Value: value})
		if value != "" {
			verify = append(verify, verifyTerm{headers: []string{name}, want: value})
		}
	}
	q, impossible := ftsquery.Build(e.fts.Chain, c)
	return q, verify, impossible
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ftsMailboxGUID renders a folder GUID the way the wire expects it. An unset
// GUID stays empty rather than becoming a string of zeroes, so the caller can
// tell the folder apart from one that has an identity.
func ftsMailboxGUID(guid [16]byte) string {
	if guid == ([16]byte{}) {
		return ""
	}
	return hex.EncodeToString(guid[:])
}

// checkQueryFolders refuses a query whose full-text fan-out would exceed
// jmap_max_query_folders. The refusal names both numbers because the client
// can act on it -- narrowing inMailbox is exactly what it is being asked to
// do -- and because a truncated fan-out would answer with a subset of the
// mail while looking like the whole of it.
func (s *Server) checkQueryFolders(scope *queryScope, f *jmapcore.EmailFilter) *jmapcore.MethodError {
	if s.opts.FTS == nil || len(f.TextConditions()) == 0 {
		return nil
	}
	max := s.opts.FTS.MaxFolders
	if max <= 0 || len(scope.folders) <= max {
		return nil
	}
	return &jmapcore.MethodError{
		Type: jmapcore.ErrInvalidArguments,
		Description: fmt.Sprintf(
			"a full-text filter over %d mailboxes exceeds the server limit of %d; narrow it with inMailbox",
			len(scope.folders), max),
	}
}

// prepareScope resolves every folder before any message is read, so the
// lookups overlap instead of running one per pass of the match loop.
//
// Concurrency is bounded here rather than left to the pool: an exhausted pool
// answers with an error after its wait, so more goroutines than connections
// would turn load into refusals.
func (s *Server) prepareScope(ctx context.Context, h *userHandle, accountID string, eval filterEvaluator, scope *queryScope, f *jmapcore.EmailFilter) *jmapcore.MethodError {
	width := 1
	if s.opts.FTS != nil {
		width = s.opts.FTS.requestConcurrency()
	}
	if fe, ok := eval.(*ftsEvaluator); ok {
		fe.startRequest()
	}
	// One folder's refusal is the whole query's answer, so the rest stop
	// rather than each taking a lock and a round trip for a result that will
	// be discarded. Cancelling also carries the caller's own deadline down:
	// without it the backend kept working for eleven seconds after the client
	// had hung up.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, width)
	errs := make([]error, len(scope.folders))
	var wg sync.WaitGroup
	for i, sf := range scope.folders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := eval.prepare(ctx, h, sf, f); err != nil {
				errs[i] = err
				cancel()
			}
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err == nil || errors.Is(err, context.Canceled) {
			// A folder that stopped because a sibling had already decided the
			// answer is not itself a finding.
			continue
		}
		return queryPrepareError(accountID, scope.folders[i].name, err)
	}
	// Any cancellation, including a plain one. Reaching here means no folder
	// reported a real failure, so a cancelled context is the caller's own --
	// and answering it with nil would leave every folder without a stored
	// lookup, which match reads as "this filter has no text condition" and
	// passes every message. A search would answer with the whole mailbox.
	if err := ctx.Err(); err != nil {
		return &jmapcore.MethodError{Type: jmapcore.ErrServerUnavailable, Description: err.Error()}
	}
	return nil
}

// queryPrepareError maps a failure to the type that tells the client what to
// do with it: retry later, fix the request, or neither.
func queryPrepareError(accountID, folder string, err error) *jmapcore.MethodError {
	var noGUID *errFolderWithoutGUID
	switch {
	case errors.Is(err, errPoolBusy), errors.Is(err, errIndexLagging):
		// Transient: the service is alive and the condition passes on its own,
		// so serverFail would let a client show an empty result as final.
		slog.Warn("jmap: full-text search busy", "folder", folder, "err", err)
		return &jmapcore.MethodError{Type: jmapcore.ErrServerUnavailable, Description: err.Error()}
	case errors.As(err, &noGUID):
		// Not the client's doing and not fixable from the outside: it cannot
		// see which folder lacks an identity, let alone exclude it.
		slog.Error("jmap: folder cannot be searched", "folder", folder, "err", err)
		return &jmapcore.MethodError{Type: jmapcore.ErrServerFail, Description: err.Error()}
	default:
		// Everything that is not a deliberate condition of this service goes
		// to the one classifier: an FTS outage (which crosses the wire since
		// #1409) and a lock service under the index reads are the same
		// dependency failures the other methods answer, and a second answer
		// written here is how five of them drifted apart in the first place
		// (#1413).
		return storeFailure("Email/query prepare of "+folder, accountID, err)
	}
}
