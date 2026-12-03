package protocol

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// memTokens is a TokenStore keyed by the token itself.
type memTokens struct {
	mu   sync.Mutex
	toks map[string][3]string
	// gate, when set, holds every Consume until it is closed; inConsume
	// counts the Consumes waiting on it.
	gate      chan struct{}
	inConsume sync.WaitGroup
}

func (m *memTokens) Issue(user, session, service string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tok := fmt.Sprintf("tok%d", len(m.toks))
	m.toks[tok] = [3]string{user, session, service}
	return tok, nil
}

func (m *memTokens) Validate(tok string) (string, string, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.toks[tok]
	return v[0], v[1], v[2], ok
}

func (m *memTokens) ConsumeAll(toks []string) []bool {
	out := make([]bool, len(toks))
	for i, tok := range toks {
		out[i] = m.Consume(tok)
	}
	return out
}

func (m *memTokens) Consume(tok string) bool {
	if m.gate != nil {
		m.inConsume.Done()
		<-m.gate
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.toks[tok]
	delete(m.toks, tok)
	return ok
}

// askedUserdb records each name it is asked for.
type askedUserdb struct {
	mu    sync.Mutex
	asked []string
	users map[string]*UserInfo
	err   error
}

func (u *askedUserdb) Lookup(name string) (*UserInfo, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asked = append(u.asked, name)
	if u.err != nil {
		return nil, u.err
	}
	if ui, ok := u.users[name]; ok {
		c := *ui
		return &c, nil
	}
	return nil, nil
}

func (u *askedUserdb) times() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.asked)
}

func verifyServer(t *testing.T, udb Userdb, opts ...ServerOption) (*varsSession, *memTokens) {
	t.Helper()
	ts := &memTokens{toks: map[string][3]string{}}
	opts = append([]ServerOption{WithTokenStore(ts), WithUserdb(udb), WithUsernameFormat("%Lu"),
		WithDefaultMailPath("~/Maildir")}, opts...)
	return serveVars(t, NewServer(nil, opts...)), ts
}

// VERIFY with userdb= checks the token and returns the token's user's userdb
// record in the same reply, after the marker, its mail path filled from the
// default as USER fills it (#2724).
func TestVerifyWithUserdbReturnsTheRecord(t *testing.T) {
	udb := &askedUserdb{users: map[string]*UserInfo{
		"alice@example.com": {Username: "alice@example.com", Home: "/srv/alice", QuotaRules: []string{"*:storage=1G"}},
	}}
	s, ts := verifyServer(t, udb)
	tok, _ := ts.Issue("alice@example.com", "s1", "lmtp")

	// The address's spelling goes through auth_username_format before it is
	// held against the token's user.
	f := s.send("VERIFY\t%d\t%s\tuser=Alice@Example.COM\tsession=\tuserdb=lmtp", tok)
	if f[0] != "OK" {
		t.Fatalf("reply %q", f)
	}
	want := []string{"user=alice@example.com", "session=s1", "service=lmtp", "userdb=yes"}
	if got := f[2:6]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("named fields %q, want %q", got, want)
	}
	// The record is what USER on the master listener answers for the same
	// user, field for field.
	m := NewMasterServer(udb, WithMasterUsernameFormat("%Lu"), WithMasterDefaultMailPath("~/Maildir"))
	addr := serveMasterServer(t, m)
	conn, rd := dialMaster(t, addr)
	drainHandshake(t, rd)
	fmt.Fprintf(conn, "USER\t1\talice@example.com\tservice=lmtp\n")
	line, err := rd.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	user := strings.Split(strings.TrimRight(line, "\n"), "\t")
	if got, want := strings.Join(f[6:], " "), strings.Join(user[3:], " "); got != want || got == "" {
		t.Errorf("VERIFY record %q, USER record %q", got, want)
	}
	if udb.times() != 2 {
		t.Errorf("userdb asked %d times, want 1 for VERIFY and 1 for USER", udb.times())
	}
}

// After the token holds: NOTFOUND for a user the userdb does not know, FAIL
// with a userdb reason when it cannot answer. Before: a bad token is a bare
// FAIL and the userdb is not asked.
func TestVerifyWithUserdbAnswers(t *testing.T) {
	udb := &askedUserdb{users: map[string]*UserInfo{}}
	s, ts := verifyServer(t, udb)

	ghost, _ := ts.Issue("ghost@example.com", "s1", "lmtp")
	if f := s.send("VERIFY\t%d\t%s\tuser=ghost@example.com\tsession=\tuserdb=lmtp", ghost); f[0] != "NOTFOUND" {
		t.Errorf("unknown user: %q, want NOTFOUND", f)
	}

	udb.mu.Lock()
	udb.err = errors.New("db down")
	udb.mu.Unlock()
	f := s.send("VERIFY\t%d\t%s\tuser=ghost@example.com\tsession=\tuserdb=lmtp", ghost)
	if f[0] != "FAIL" || len(f) < 3 || !strings.HasPrefix(f[2], "reason=userdb: ") {
		t.Errorf("userdb down: %q, want FAIL reason=userdb: ...", f)
	}

	n := udb.times()
	if f := s.send("VERIFY\t%d\tnope\tuser=ghost@example.com\tsession=\tuserdb=lmtp"); f[0] != "FAIL" || len(f) != 2 {
		t.Errorf("bad token: %q, want a bare FAIL", f)
	}
	if f := s.send("VERIFY\t%d\t%s\tuser=bob@example.com\tsession=\tuserdb=lmtp", ghost); f[0] != "FAIL" || len(f) != 2 {
		t.Errorf("token of another user: %q, want a bare FAIL", f)
	}
	if udb.times() != n {
		t.Error("userdb asked for a token that did not hold")
	}
}

// VERIFY without userdb= is the reply it always was, and asks no userdb.
func TestVerifyWithoutUserdbUnchanged(t *testing.T) {
	udb := &askedUserdb{users: map[string]*UserInfo{"alice@example.com": {Username: "alice@example.com"}}}
	s, ts := verifyServer(t, udb)
	tok, _ := ts.Issue("alice@example.com", "s1", "imap")
	f := s.send("VERIFY\t%d\t%s\tuser=alice@example.com\tsession=s1", tok)
	if strings.Join(f[2:], " ") != "user=alice@example.com session=s1 service=imap" {
		t.Errorf("reply %q", f)
	}
	if udb.times() != 0 {
		t.Error("plain VERIFY asked the userdb")
	}
}

// CONSUMEs on one connection run at once, under the same bound as VERIFY: a
// delivery retires all its recipients' tokens together (#2724). Five held in
// the store at the same time prove none waits for another.
func TestConsumesOnOneConnectionRunAtOnce(t *testing.T) {
	udb := &askedUserdb{users: map[string]*UserInfo{}}
	s, ts := verifyServer(t, udb)
	var toks []string
	for i := range 5 {
		tok, _ := ts.Issue(fmt.Sprintf("u%d@example.com", i), "s", "lmtp")
		toks = append(toks, tok)
	}
	ts.gate = make(chan struct{})
	ts.inConsume.Add(len(toks))
	before := histCount(t, requestSeconds, "CONSUME", "ok")
	for i, tok := range toks {
		fmt.Fprintf(s.conn, "CONSUME\t%d\t%s\n", 100+i, tok)
	}
	all := make(chan struct{})
	go func() { ts.inConsume.Wait(); close(all) }()
	select {
	case <-all:
	case <-time.After(5 * time.Second):
		t.Fatal("the five CONSUMEs did not all start: they run one after another")
	}
	close(ts.gate)
	for range toks {
		if f := strings.Split(s.line(), "\t"); f[0] != "OK" {
			t.Errorf("CONSUME reply %q", f)
		}
	}
	// A duration is observed after its reply is written, so the last one may
	// land just after the last reply is read.
	deadline := time.Now().Add(2 * time.Second)
	for histCount(t, requestSeconds, "CONSUME", "ok")-before < uint64(len(toks)) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if d := histCount(t, requestSeconds, "CONSUME", "ok") - before; d != uint64(len(toks)) {
		t.Errorf("CONSUME durations observed %d, want %d", d, len(toks))
	}
}

// USER on the master listener observes its own time on the server, by
// result, beside its request counter (#2724).
func TestMasterUserObservesItsDuration(t *testing.T) {
	addr := serveMaster(t, &nonIteratorUserdb{users: map[string]*UserInfo{
		"u@example.com": {Username: "u@example.com", Home: "/srv/u"},
	}})
	ok0 := histCount(t, masterRequestSeconds, "USER", "ok")
	nf0 := histCount(t, masterRequestSeconds, "USER", "notfound")
	conn, rd := dialMaster(t, addr)
	drainHandshake(t, rd)
	for i, u := range []string{"u@example.com", "nobody@example.com"} {
		fmt.Fprintf(conn, "USER\t%d\t%s\n", i+1, u)
		if _, err := rd.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	// Each duration is observed after its reply is written.
	deadline := time.Now().Add(2 * time.Second)
	for (histCount(t, masterRequestSeconds, "USER", "ok")-ok0 < 1 || histCount(t, masterRequestSeconds, "USER", "notfound")-nf0 < 1) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if d := histCount(t, masterRequestSeconds, "USER", "ok") - ok0; d != 1 {
		t.Errorf("USER ok observed %d times, want 1", d)
	}
	if d := histCount(t, masterRequestSeconds, "USER", "notfound") - nf0; d != 1 {
		t.Errorf("USER notfound observed %d times, want 1", d)
	}
}

func histCount(t *testing.T, h *prometheus.HistogramVec, labels ...string) uint64 {
	t.Helper()
	var m dto.Metric
	if err := h.WithLabelValues(labels...).(prometheus.Histogram).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

// serveMasterServer is serveMaster for a server built with options.
func serveMasterServer(t *testing.T, srv *MasterServer) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go srv.Serve(ctx, ln) //nolint:errcheck
	t.Cleanup(cancel)
	return ln.Addr().String()
}

// CONSUME with several tokens retires them in one request and names the
// positions already gone; one token answers as it always did (#2789).
func TestConsumeListForm(t *testing.T) {
	s, ts := verifyServer(t, &askedUserdb{users: map[string]*UserInfo{}})
	var toks []string
	for i := range 3 {
		tok, _ := ts.Issue(fmt.Sprintf("u%d@example.com", i), "s", "lmtp")
		toks = append(toks, tok)
	}
	if f := s.send("CONSUME\t%d\t%s\t%s", toks[0], toks[1]); strings.Join(f[2:], " ") != "" || f[0] != "OK" {
		t.Errorf("all there: %q, want a bare OK", f)
	}
	if f := s.send("CONSUME\t%d\t%s\t%s\t%s", toks[0], toks[2], toks[1]); f[0] != "OK" || len(f) != 3 || f[2] != "gone=0,2" {
		t.Errorf("two gone: %q, want OK gone=0,2", f)
	}
	single, _ := ts.Issue("solo@example.com", "s", "imap")
	if f := s.send("CONSUME\t%d\t%s", single); f[0] != "OK" || len(f) != 2 {
		t.Errorf("one token: %q, want OK", f)
	}
	if f := s.send("CONSUME\t%d\t%s", single); f[0] != "FAIL" || len(f) != 2 {
		t.Errorf("one token, gone: %q, want a bare FAIL", f)
	}
	if f := s.send("CONSUME\t%d"); f[0] != "FAIL" {
		t.Errorf("no token: %q, want FAIL", f)
	}
}
