package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	ftsquery "github.com/yarilomail/yarilo/v2/internal/fts/query"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// stubFTS answers lookups from a script, and records what it was asked and how
// much of it overlapped -- the fan-out's width is a claim only a counter can
// falsify.
type stubFTS struct {
	mu sync.Mutex
	// byFolder maps a folder name to what the lookup returns for it.
	byFolder map[string]fts.Result
	// err, when set, is returned for every lookup.
	err error
	// hold blocks each lookup until closed, so overlapping calls are observable.
	hold chan struct{}
	// delay per folder, to answer out of scope order.
	delay map[string]time.Duration

	// statusUID is what the index reports as indexed; prepends counts the
	// priority-index requests a lagging folder triggered. Zero means the index
	// is behind every message, so a fixture that is not about lagging must say
	// so -- searching a stale index is refused now, not answered.
	statusUID uint32
	prepends  int32
	// queuedFor answers that many Status calls with a queued pass at
	// statusUID, then the folder caught up by a running one.
	queuedFor int
	// jobs, when set, is the job state of the Status calls in a circle, at
	// statusUID.
	jobs []fts.JobState
	// script, when set, answers the n-th Status call, the last repeated.
	script []fts.Status
	// statusErr and prependErr, when set, fail every Status and Prepend call.
	statusErr, prependErr error

	asked    []string
	statuses map[string]int // Status calls per folder
	queries  []fts.Query
	inFlight int32
	maxSeen  int32
}

func (s *stubFTS) Lookup(_ string, mbox fts.MailboxRef, q fts.Query) (fts.Result, error) {
	n := atomic.AddInt32(&s.inFlight, 1)
	for {
		seen := atomic.LoadInt32(&s.maxSeen)
		if n <= seen || atomic.CompareAndSwapInt32(&s.maxSeen, seen, n) {
			break
		}
	}
	defer atomic.AddInt32(&s.inFlight, -1)

	s.mu.Lock()
	s.asked = append(s.asked, mbox.Name)
	s.queries = append(s.queries, q)
	d := s.delay[mbox.Name]
	s.mu.Unlock()
	if s.hold != nil {
		<-s.hold
	}
	if d > 0 {
		time.Sleep(d)
	}
	if s.err != nil {
		return fts.Result{}, s.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.byFolder[mbox.Name], nil
}

func (s *stubFTS) concurrentPeak() int { return int(atomic.LoadInt32(&s.maxSeen)) }

func (s *stubFTS) Index(string, fts.MailboxRef, uint32, int) error { return nil }
func (s *stubFTS) Prepend(string, fts.MailboxRef, uint32) error {
	atomic.AddInt32(&s.prepends, 1)
	return s.prependErr
}
func (s *stubFTS) Expunge(string, fts.MailboxRef, uint32, [16]byte) error { return nil }
func (s *stubFTS) Rescan(string, fts.MailboxRef) error                    { return nil }
func (s *stubFTS) RescanUser(string) ([]string, error)                    { return nil, nil }
func (s *stubFTS) Counts(string) (uint64, uint64, uint64, uint64, error)  { return 0, 0, 0, 0, nil }
func (s *stubFTS) Optimize(string) error                                  { return nil }
func (s *stubFTS) Status(_ string, mbox fts.MailboxRef) (fts.Status, error) {
	s.mu.Lock()
	if s.statuses == nil {
		s.statuses = map[string]int{}
	}
	s.statuses[mbox.Name]++
	n := s.statuses[mbox.Name]
	s.mu.Unlock()
	if s.statusErr != nil {
		return fts.Status{}, s.statusErr
	}
	switch {
	case len(s.script) > 0:
		return s.script[min(n, len(s.script))-1], nil
	case len(s.jobs) > 0:
		return fts.Status{LastUID: s.statusUID, Job: s.jobs[(n-1)%len(s.jobs)]}, nil
	case s.queuedFor > 0 && n <= s.queuedFor:
		return fts.Status{LastUID: s.statusUID, Job: fts.JobQueued}, nil
	case s.queuedFor > 0:
		return fts.Status{LastUID: 1, Job: fts.JobRunning}, nil
	}
	return fts.Status{LastUID: s.statusUID, Checksum: 0, Job: fts.JobRunning}, nil
}
func (s *stubFTS) Close() error { return nil }

// searchServer builds a server whose account has the named folders, each with
// one message carrying body as its text, and wires the stub as the FTS client.
func searchServer(t *testing.T, stub *stubFTS, maxConns, maxFolders int, folders map[string]string) *Server {
	t.Helper()
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}

	mb := maildir.New()
	box := mb.OpenUser(info)
	t.Cleanup(func() { box.Close() }) //nolint:errcheck
	if err := box.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	locker := &testLocker{}
	idx := file.New(file.WithLocker(locker))
	ui := idx.OpenUser(info)

	names := make([]string, 0, len(folders))
	for name := range folders {
		names = append(names, name)
	}
	for _, name := range names {
		if name != "INBOX" {
			if err := box.Create(name); err != nil {
				t.Fatalf("create %s: %v", name, err)
			}
		}
		raw := "Subject: probe\r\nFrom: alice@example.com\r\n\r\n" + folders[name] + "\r\n"
		fname, vsize, guid, err := box.Save(name, strings.NewReader(raw), 1, int64(len(raw)), nil, nil, [16]byte{})
		if err != nil {
			t.Fatalf("save %s: %v", name, err)
		}
		f, err := ui.OpenFolder(name, 0)
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		meta := &mailbox.MessageMeta{
			UID: 1, Size: uint32(len(raw)), VSize: vsize, GUID: guid,
			InternalDate: time.Now(),
		}
		if err := mailboxbase.NameSaved(box, name, fname, meta); err != nil {
			t.Fatalf("name: %v", err)
		}
		if err := ui.AppendMessage(f.ID, meta); err != nil {
			t.Fatalf("append %s: %v", name, err)
		}
	}
	if err := ui.Close(); err != nil {
		t.Fatalf("index close: %v", err)
	}

	chain, err := language.NewMultiChain([]string{"english"}, nil, nil, language.DefaultTokenMaxLen, language.DefaultAddressMaxLen, 10)
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	return New(Options{
		Trust:  ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
		Limits: testLimits(),
		FTS: &FTS{
			Client: stub, Chain: chain, MaxConns: maxConns, MaxFolders: maxFolders,
		},
		Storage: &Storage{
			Mailbox:     maildir.New(),
			Index:       file.New(file.WithLocker(locker)),
			ResolveUser: func(string) (*mailbox.UserInfo, error) { return info, nil },
			Locker:      locker,
		},
	})
}

func folderSet(n int, body string) map[string]string {
	out := map[string]string{"INBOX": body}
	for i := 1; i < n; i++ {
		out[fmt.Sprintf("F%02d", i)] = body
	}
	return out
}

// The ceiling bounds one request's fan-out. Both sides of the boundary are
// asserted: a limit that refused everything would pass a one-sided test.
func TestEmailQueryFolderCeiling(t *testing.T) {
	const n = 4
	t.Run("at the limit the query runs", func(t *testing.T) {
		stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}}
		s := searchServer(t, stub, 4, n, folderSet(n, "hello"))
		got := emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"}}`)
		if got["queryState"] == nil {
			t.Errorf("query at the limit did not run: %v", got)
		}
	})

	t.Run("one folder over the limit is refused", func(t *testing.T) {
		stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}}
		s := searchServer(t, stub, 4, n-1, folderSet(n, "hello"))
		err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"}}`)
		if err["type"] != "invalidArguments" {
			t.Errorf("type = %v, want invalidArguments (the client can narrow inMailbox)", err["type"])
		}
		desc, _ := err["description"].(string)
		if !strings.Contains(desc, fmt.Sprint(n)) || !strings.Contains(desc, fmt.Sprint(n-1)) {
			t.Errorf("description %q names neither the count nor the limit", desc)
		}
		if len(stub.asked) != 0 {
			t.Errorf("refused query still asked the service: %v", stub.asked)
		}
	})

	// Without a text condition there is no fan-out, so the ceiling has nothing
	// to bound -- otherwise this test would be pinning the folder count.
	t.Run("a query with no text condition ignores the ceiling", func(t *testing.T) {
		stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}}
		s := searchServer(t, stub, 4, 1, folderSet(n, "hello"))
		got := emailQuery(t, s, `{"accountId":"`+testAccount+`"}`)
		if got["queryState"] == nil {
			t.Errorf("a non-text query was refused by the full-text ceiling: %v", got)
		}
	})
}

// A Maybe is the engine saying "possibly": it must be confirmed against the
// message before it reaches a client, which is the invariant IMAP holds too.
func TestEmailQueryVerifiesMaybeResults(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantHit bool
	}{
		{"a maybe that really contains the text is kept", "the needle is here", true},
		{"a maybe that does not is dropped", "no such word", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{"INBOX": {Maybe: []uint32{1}}}}
			s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": tc.body})
			got := emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
			ids := idsOf(t, got)
			if tc.wantHit && len(ids) != 1 {
				t.Errorf("ids = %v, want the verified message", ids)
			}
			if !tc.wantHit && len(ids) != 0 {
				t.Errorf("ids = %v, want none: the candidate does not contain the text", ids)
			}
		})
	}
}

// "text" spans the address headers and the subject as well as the body (RFC
// 8621 4.4.1), and the index matched the decoded header -- so a candidate
// whose only hit is an encoded subject is a legitimate one. Confirming against
// the raw body alone would drop it, and the loss would be silent.
func TestEmailQueryVerifiesTextConditionsBeyondTheBody(t *testing.T) {
	cases := []struct {
		name    string
		headers string
		body    string
		want    string
		wantHit bool
	}{
		{"the hit is in the subject", "Subject: about the needle\r\nFrom: alice@example.com\r\n", "nothing here", "needle", true},
		{"the hit is in an encoded subject",
			"Subject: =?utf-8?B?0L3QsNC50YLQuNC90LrQsA==?=\r\nFrom: alice@example.com\r\n", "nothing here", "\u043d\u0430\u0439\u0442\u0438\u043d\u043a\u0430", true},
		{"the hit is in the from address", "Subject: hi\r\nFrom: needle@example.com\r\n", "nothing here", "needle", true},
		{"nowhere at all", "Subject: hi\r\nFrom: alice@example.com\r\n", "nothing here", "needle", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{"INBOX": {Maybe: []uint32{1}}}}
			s := rawMessageServer(t, stub, tc.headers+"\r\n"+tc.body+"\r\n")
			got := emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"`+tc.want+`"}}`)
			ids := idsOf(t, got)
			if tc.wantHit && len(ids) != 1 {
				t.Errorf("ids = %v, want the candidate confirmed", ids)
			}
			if !tc.wantHit && len(ids) != 0 {
				t.Errorf("ids = %v, want none", ids)
			}
		})
	}
}

// A Definite needs no message read, so it is answered even when the message is
// unreadable -- and that is what makes the Maybe case above about verification
// rather than about reading files.
func TestEmailQueryTrustsDefiniteResults(t *testing.T) {
	stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
	s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "no such word"})
	got := emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
	if ids := idsOf(t, got); len(ids) != 1 {
		t.Errorf("ids = %v, want the definite hit", ids)
	}
}

// waitForPeak blocks until that many lookups have been in flight at once.
func waitForPeak(t *testing.T, stub *stubFTS, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for stub.concurrentPeak() < want {
		if time.Now().After(deadline) {
			t.Fatalf("only %d lookups ever overlapped, want %d", stub.concurrentPeak(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// One request takes at most half the pool, so a second request always has
// connections left rather than being refused by a queue of our own making.
func TestEmailQueryFanOutIsBounded(t *testing.T) {
	const folders = 8
	stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}, hold: make(chan struct{})}
	s := searchServer(t, stub, 4, folders, folderSet(folders, "hello"))

	done := make(chan struct{})
	go func() {
		defer close(done)
		emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"}}`)
	}()
	// Wait for the wave rather than sleeping for it: the work before a lookup
	// is not fixed, and a margin that fits today measures the machine.
	waitForPeak(t, stub, 2)
	close(stub.hold)
	<-done

	if peak := stub.concurrentPeak(); peak != 2 {
		t.Errorf("peak concurrent lookups = %d, want 2 (half of fts_max_conns=4)", peak)
	}
	if len(stub.asked) != folders {
		t.Errorf("asked %d folders, want %d", len(stub.asked), folders)
	}
}

// Sorting happens after the merge, so the order cannot depend on which folder
// answered first.
func TestEmailQueryOrderIndependentOfAnswerOrder(t *testing.T) {
	bodies := folderSet(3, "hello")
	stub := &stubFTS{
		statusUID: 1,
		byFolder:  map[string]fts.Result{},
		delay:     map[string]time.Duration{"INBOX": 40 * time.Millisecond},
	}
	for name := range bodies {
		stub.byFolder[name] = fts.Result{Definite: []uint32{1}}
	}
	s := searchServer(t, stub, 4, 8, bodies)

	first := idsOf(t, emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"},
		"sort":[{"property":"size"},{"property":"receivedAt"}]}`))
	stub.delay = map[string]time.Duration{"F01": 40 * time.Millisecond}
	second := idsOf(t, emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"},
		"sort":[{"property":"size"},{"property":"receivedAt"}]}`))

	if strings.Join(first, ",") != strings.Join(second, ",") {
		t.Errorf("order changed with the answer order: %v then %v", first, second)
	}
}

// The three failures a client must be able to tell apart: retry, do not retry,
// and fix the request. Only the last is the client's fault.
func TestEmailQueryFailureTypes(t *testing.T) {
	t.Run("a lookup failure is final", func(t *testing.T) {
		stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}, err: errors.New("engine down")}
		s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "hello"})
		err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"}}`)
		if err["type"] != "serverFail" {
			t.Errorf("type = %v, want serverFail", err["type"])
		}
	})

	// An exhausted pool is our own queue, not a broken service: telling the
	// client it is final would show an empty result as the answer.
	t.Run("an exhausted pool is transient", func(t *testing.T) {
		stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}, err: ftsproto.ErrPoolExhausted}
		s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "hello"})
		err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"}}`)
		if err["type"] != "serverUnavailable" {
			t.Errorf("type = %v, want serverUnavailable", err["type"])
		}
	})
}

// Without a client the text conditions are named as unsupported rather than
// answered from the index alone, which would return a confidently wrong set.
func TestEmailQueryWithoutFTSRefusesTextConditions(t *testing.T) {
	s := storedServer(t)
	err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"hello"}}`)
	if err["type"] != "unsupportedFilter" {
		t.Errorf("type = %v, want unsupportedFilter", err["type"])
	}
}

// emailQueryError runs an Email/query expected to fail and returns the method
// error object, since callAPI treats a failure as fatal.
func snippetGetError(t *testing.T, s *Server, args string) map[string]any {
	t.Helper()
	return methodError(t, s, "SearchSnippet/get", args)
}

func emailQueryError(t *testing.T, s *Server, args string) map[string]any {
	t.Helper()
	return methodError(t, s, "Email/query", args)
}

// methodError runs a call expected to fail and returns the error object, since
// callAPI treats a failure as fatal.
func methodError(t *testing.T, s *Server, method, args string) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, apiRequest(`{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[
		["`+method+`",`+args+`,"c0"]]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
	var resp struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var name string
	if err := json.Unmarshal(resp.MethodResponses[0][0], &name); err != nil {
		t.Fatalf("response name: %v", err)
	}
	var args2 map[string]any
	if err := json.Unmarshal(resp.MethodResponses[0][1], &args2); err != nil {
		t.Fatalf("response args: %v", err)
	}
	if name != "error" {
		t.Fatalf("call succeeded, want a method error: %v", args2)
	}
	return args2
}

// A lagging index is not an empty mailbox. IMAP falls back to the exact scan
// here; Email/query cannot, so it says "retry" instead of answering from a
// half-indexed folder.
func TestEmailQueryWaitsForALaggingIndexThenAsksForARetry(t *testing.T) {
	t.Run("still behind when the budget runs out", func(t *testing.T) {
		stub := &stubFTS{byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
		s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
		s.opts.FTS.AddMissing = "priority"
		s.opts.FTS.Timeout = 300 * time.Millisecond

		err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
		if err["type"] != "serverUnavailable" {
			t.Errorf("type = %v, want serverUnavailable so the client retries", err["type"])
		}
		if atomic.LoadInt32(&stub.prepends) == 0 {
			t.Error("the lagging folder was never queued for indexing")
		}
	})

	// Without fts_search_add_missing there is nothing to queue -- but noticing
	// the lag needs no knob, and searching a folder known to be half-indexed
	// would answer with less mail than the account holds.
	t.Run("behind with no add-missing knob refuses at once", func(t *testing.T) {
		stub := &stubFTS{byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
		s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
		s.opts.FTS.AddMissing = ""

		err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
		if err["type"] != "serverUnavailable" {
			t.Errorf("type = %v, want serverUnavailable", err["type"])
		}
		if n := atomic.LoadInt32(&stub.prepends); n != 0 {
			t.Errorf("queued %d indexing requests without the knob, want 0", n)
		}
	})

	// A pass that waits for a worker longer than the stall time is not a
	// stalled index: the query waits for it and answers (#3064).
	t.Run("queued past the stall time, then caught up", func(t *testing.T) {
		stub := &stubFTS{queuedFor: 50, byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
		s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
		s.opts.FTS.AddMissing = "priority"
		s.opts.FTS.Timeout = 5 * time.Second
		s.opts.FTS.PollInterval, s.opts.FTS.StallTimeout = time.Millisecond, 10*time.Millisecond

		got := emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
		if ids := idsOf(t, got); len(ids) != 1 {
			t.Errorf("ids = %v, want the hit once the queued pass ran", ids)
		}
	})

	// Once the pass has had its turn, a flat checkpoint is a stall whatever the
	// state, and a missing pass is asked for once: the query gives up within
	// the stall time (#3064).
	for name, jobs := range map[string][]fts.JobState{
		"idle on every poll":                {fts.JobIdle},
		"idle, queued, running in a circle": {fts.JobIdle, fts.JobQueued, fts.JobRunning},
	} {
		t.Run(name, func(t *testing.T) {
			stub := &stubFTS{jobs: jobs, byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
			s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
			s.opts.FTS.AddMissing = "priority"
			s.opts.FTS.Timeout = 5 * time.Second
			s.opts.FTS.PollInterval, s.opts.FTS.StallTimeout = time.Millisecond, 10*time.Millisecond

			err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
			if err["type"] != "serverUnavailable" {
				t.Errorf("type = %v, want serverUnavailable", err["type"])
			}
			if n := atomic.LoadInt32(&stub.prepends); n != 2 {
				t.Errorf("%d PREPENDs, want 2: the first and one again", n)
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			// 10 counted polls, the re-asked pass's first queued poll, and
			// the first status.
			if n := stub.statuses["INBOX"]; n > 15 {
				t.Errorf("%d Status calls, want at most 15: it waited past the stall", n)
			}
		})
	}

	// A pass asked for again has not had its turn while it is queued; an idle
	// poll after that ask is a stall at once, and so is the queue after it.
	behind := func(job fts.JobState) fts.Status { return fts.Status{LastUID: 0, Job: job} }
	queued50 := func() []fts.Status {
		out := make([]fts.Status, 50)
		for i := range out {
			out[i] = behind(fts.JobQueued)
		}
		return out
	}
	caught := fts.Status{LastUID: 1, Job: fts.JobRunning}
	for _, tc := range []struct {
		name     string
		script   []fts.Status
		answered bool
	}{
		{"a pass asked for again waits its turn",
			append(append([]fts.Status{behind(fts.JobQueued), behind(fts.JobIdle)}, queued50()...), caught), true},
		{"idle again after the second ask counts at once",
			append(append([]fts.Status{behind(fts.JobQueued), behind(fts.JobIdle), behind(fts.JobIdle)}, queued50()...), caught), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubFTS{script: tc.script, byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
			s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
			s.opts.FTS.AddMissing = "priority"
			s.opts.FTS.Timeout = 5 * time.Second
			s.opts.FTS.PollInterval, s.opts.FTS.StallTimeout = time.Millisecond, 10*time.Millisecond
			q := `{"accountId":"` + testAccount + `","filter":{"text":"needle"}}`
			if tc.answered {
				if ids := idsOf(t, emailQuery(t, s, q)); len(ids) != 1 {
					t.Errorf("ids = %v, want the hit once the second pass ran", ids)
				}
			} else if err := emailQueryError(t, s, q); err["type"] != "serverUnavailable" {
				t.Errorf("type = %v, want serverUnavailable", err["type"])
			}
			if n := atomic.LoadInt32(&stub.prepends); n != 2 {
				t.Errorf("%d PREPENDs, want 2", n)
			}
		})
	}

	// Caught up in time: the same wiring must then answer normally, or the
	// case above would pass with a catch-up that never succeeds.
	t.Run("caught up in time", func(t *testing.T) {
		stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
		s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
		s.opts.FTS.AddMissing = "priority"
		s.opts.FTS.Timeout = 300 * time.Millisecond

		got := emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
		if ids := idsOf(t, got); len(ids) != 1 {
			t.Errorf("ids = %v, want the hit from a caught-up index", ids)
		}
	})
}

// The waiting budget is the request's, not each folder's: a folder that starts
// once it is spent does not wait at all, where a budget of its own would poll.
func TestLaggingIndexBudgetIsPerRequest(t *testing.T) {
	stub := &stubFTS{byFolder: map[string]fts.Result{}} // statusUID 0: the folder is behind
	s := searchServer(t, stub, 4, 1, folderSet(1, "needle"))
	s.opts.FTS.AddMissing = "priority"
	s.opts.FTS.Timeout = time.Hour

	info, err := s.opts.Storage.ResolveUser(testUser)
	if err != nil {
		t.Fatal(err)
	}
	box := s.opts.Storage.Mailbox.OpenUser(info)
	idx := s.opts.Storage.Index.OpenUser(info)
	t.Cleanup(func() { idx.Close(); box.Close() }) //nolint:errcheck
	f, err := idx.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	h := &userHandle{info: info, box: box, mbox: mailboxbase.Open(box, idx)}
	eval := s.newFTSEvaluator(h)
	eval.startRequest()
	eval.deadline = time.Now().Add(-time.Second) // the siblings spent it

	err = eval.catchUp(context.Background(), h, scopeFolder{name: "INBOX", id: f.ID, guid: "g", uidValidity: f.UIDValidity})
	if !errors.Is(err, errIndexLagging) {
		t.Errorf("catchUp after the budget answered %v, want the lagging refusal", err)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if n := stub.statuses["INBOX"]; n != 1 {
		t.Errorf("the index was asked %d times, want once: the folder waited on a budget of its own", n)
	}
}

// A folder with no GUID cannot be searched: the index is keyed by it (#1183).
// Skipping such a folder would answer from part of the account while looking
// like the whole of it, so the query refuses -- and as serverFail, not
// invalidArguments: the client named nothing wrong and cannot see which folder
// to exclude.
func TestFolderWithoutGUIDRefusesRatherThanSkips(t *testing.T) {
	stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}}
	s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "hello"})
	eval := s.newFTSEvaluator(&userHandle{info: &mailbox.UserInfo{Username: testUser}})

	text := "hello"
	err := eval.prepare(context.Background(), nil, scopeFolder{name: "Broken", id: 7}, &jmapcore.EmailFilter{Text: &text})
	var noGUID *errFolderWithoutGUID
	if !errors.As(err, &noGUID) {
		t.Fatalf("prepare on a folder with no GUID returned %v, want the refusal", err)
	}
	if len(stub.asked) != 0 {
		t.Errorf("the service was asked about a folder with no identity: %v", stub.asked)
	}

	merr := queryPrepareError("acc-1", "Broken", err)
	if merr.Type != jmapcore.ErrServerFail {
		t.Errorf("type = %s, want serverFail", merr.Type)
	}
	if !strings.Contains(merr.Description, "Broken") {
		t.Errorf("description %q does not name the folder", merr.Description)
	}
}

// The transient conditions map to the type that says "retry"; each is asserted
// where the mapping happens, since a query cannot easily produce both.
func TestPrepareErrorsCarryTheirRetryability(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"an exhausted pool", errPoolBusy, jmapcore.ErrServerUnavailable},
		{"a lagging index", errIndexLagging, jmapcore.ErrServerUnavailable},
		{"a broken lookup", errors.New("engine down"), jmapcore.ErrServerFail},
		// The dependency arms now come from the one classifier, so they are
		// asserted here too: this is the seam a client's answer is built at,
		// and it must tell an outage from a defect (#1413).
		{"the fts service could not reach its own dependency",
			fmt.Errorf("ftsproto: server: userdb unreachable: %w", ftsproto.ErrUnavailable),
			jmapcore.ErrServerUnavailable},
		{"the lock service is being redeployed",
			fmt.Errorf("fileindex: read: %w", locks.ErrUnavailable),
			jmapcore.ErrServerUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := queryPrepareError("acc-1", "F", tc.err).Type; got != tc.want {
				t.Errorf("type = %s, want %s", got, tc.want)
			}
		})
	}
}

// rawMessageServer is searchServer with one INBOX message written verbatim, so
// a test can put the searchable text where it means to.
func rawMessageServer(t *testing.T, stub *stubFTS, raw string) *Server {
	t.Helper()
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}

	mb := maildir.New()
	box := mb.OpenUser(info)
	t.Cleanup(func() { box.Close() }) //nolint:errcheck
	if err := box.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	locker := &testLocker{}
	idx := file.New(file.WithLocker(locker))
	ui := idx.OpenUser(info)

	fname, vsize, guid, err := box.Save("INBOX", strings.NewReader(raw), 1, int64(len(raw)), nil, nil, [16]byte{})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	f, err := ui.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatalf("open INBOX: %v", err)
	}
	meta := &mailbox.MessageMeta{UID: 1, Size: uint32(len(raw)), VSize: vsize, GUID: guid, InternalDate: time.Now()}
	if err := mailboxbase.NameSaved(box, f.Name, fname, meta); err != nil {
		t.Fatalf("name: %v", err)
	}
	meta.GUID = guid
	if err := ui.AppendMessage(f.ID, meta); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := ui.Close(); err != nil {
		t.Fatalf("index close: %v", err)
	}

	chain, err := language.NewMultiChain([]string{"english"}, nil, nil, language.DefaultTokenMaxLen, language.DefaultAddressMaxLen, 10)
	if err != nil {
		t.Fatalf("chain: %v", err)
	}
	return New(Options{
		Trust:  ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
		Limits: testLimits(),
		FTS:    &FTS{Client: stub, Chain: chain, MaxConns: 4, MaxFolders: 8},
		Storage: &Storage{
			Mailbox:     maildir.New(),
			Index:       file.New(file.WithLocker(locker)),
			ResolveUser: func(string) (*mailbox.UserInfo, error) { return info, nil },
			Locker:      locker,
		},
	})
}

// One folder's refusal is the whole query's answer, so the rest must stop
// instead of each taking a lock and a round trip for a result nobody will
// read. On the sandbox this walked dozens of folders and finished eleven
// seconds after the client had hung up (#1214).
func TestFanOutStopsAtTheFirstRefusal(t *testing.T) {
	const folders = 8
	stub := &stubFTS{
		statusUID: 1,
		byFolder:  map[string]fts.Result{},
		err:       errors.New("engine down"),
		delay:     map[string]time.Duration{},
	}
	// Every lookup is slow, so a run that walks them all takes visibly longer
	// than one that stops.
	for name := range folderSet(folders, "needle") {
		stub.delay[name] = 60 * time.Millisecond
	}
	s := searchServer(t, stub, 4, folders, folderSet(folders, "needle"))

	if err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`); err["type"] != "serverFail" {
		t.Errorf("type = %v, want serverFail", err["type"])
	}

	asked := len(stub.asked)
	// Two at a time: without the early stop all eight are asked; with it only
	// the wave in flight when the first failed.
	if asked >= folders {
		t.Errorf("asked %d of %d folders: the fan-out did not stop at the first refusal", asked, folders)
	}
}

// A wedged index never advances, so waiting out the budget only guarantees the
// client is gone before the answer arrives. IMAP grew this exit in #629.
func TestCatchUpGivesUpWhenTheIndexIsNotAdvancing(t *testing.T) {
	stub := &stubFTS{byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}} // statusUID 0 forever
	s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
	s.opts.FTS.AddMissing = "priority"
	s.opts.FTS.Timeout = 30 * time.Second // the budget a deployment actually runs with

	start := time.Now()
	err := emailQueryError(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
	elapsed := time.Since(start)

	if err["type"] != "serverUnavailable" {
		t.Errorf("type = %v, want serverUnavailable", err["type"])
	}
	// ~2s of a flat checkpoint is enough; waiting the full 30s is the defect.
	if elapsed > 10*time.Second {
		t.Errorf("waited %v on an index that never moves, want the early exit", elapsed)
	}
}

// A cancellation that is the caller's own must be an error. Answering nil
// would leave every folder without a stored lookup, and match reads a missing
// entry as "this filter has no text condition" -- so a search would return the
// whole mailbox rather than nothing or a failure.
func TestCallerCancellationIsNotSilentlyNoFilter(t *testing.T) {
	stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}}
	s := searchServer(t, stub, 4, 8, folderSet(3, "needle"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	text := "needle"
	scope := &queryScope{folders: []scopeFolder{{name: "INBOX", id: 1, guid: "abcd"}}}
	merr := s.prepareScope(ctx, nil, "acc-1", s.newFTSEvaluator(&userHandle{info: &mailbox.UserInfo{Username: testUser}}),
		scope, &jmapcore.EmailFilter{Text: &text})

	if merr == nil {
		t.Fatal("a cancelled request produced no error: the query would run on with no filter applied")
	}
	if merr.Type != jmapcore.ErrServerUnavailable {
		t.Errorf("type = %s, want serverUnavailable", merr.Type)
	}
}

func (s *stubFTS) DropFolder(string, fts.MailboxRef) error { return nil }

func (s *stubFTS) LookupIn(string, []fts.MailboxRef, fts.Query) (fts.SetResult, error) {
	return fts.SetResult{}, nil
}

// Email/query asks the index with what ftsquery.Build makes of the same
// conditions, as IMAP SEARCH does; an empty header value asks for presence.
func TestEmailQueryAsksWhatSearchAsks(t *testing.T) {
	chain, err := language.NewMultiChain([]string{"english"}, nil, nil, language.DefaultTokenMaxLen, language.DefaultAddressMaxLen, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, filter string
		want         ftsquery.Criteria
	}{
		{"every condition", `{"text":"quarterly report","body":"invoices","subject":"running late","from":"alice","header":["X-Tag",""]}`,
			ftsquery.Criteria{
				Text: []string{"quarterly report"}, Body: []string{"invoices"},
				Header: []ftsquery.Header{{Key: "subject", Value: "running late"}, {Key: "from", Value: "alice"}, {Key: "x-tag"}},
			}},
		{"an absent condition adds no term", `{"subject":"running late"}`,
			ftsquery.Criteria{Header: []ftsquery.Header{{Key: "subject", Value: "running late"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubFTS{statusUID: 1, byFolder: map[string]fts.Result{}}
			s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "hello"})
			emailQuery(t, s, `{"accountId":"`+testAccount+`","filter":`+tc.filter+`}`)
			want, _ := ftsquery.Build(chain, tc.want)
			stub.mu.Lock()
			defer stub.mu.Unlock()
			if len(stub.queries) != 1 || !reflect.DeepEqual(stub.queries[0], want) {
				t.Errorf("Email/query asked %+v, want %+v", stub.queries, want)
			}
		})
	}
}
