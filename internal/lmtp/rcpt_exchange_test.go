package lmtp

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/authtoken"
)

// A recipient admitted by its token costs one request to yarilo-auth: the
// VERIFY that brings its userdb record. No USER, no lookup of the backend's
// own (#2724).
func TestRcptIsOneExchangeWithAuth(t *testing.T) {
	st := newTokenStand(t)
	tok := st.issue(t, "alice@example.com", "s1")
	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("alice@example.com", tok); code(r) != "250" {
		t.Fatal(r)
	}
	verifies := st.sent("VERIFY")
	if len(verifies) != 1 {
		t.Fatalf("VERIFY sent %d times, want 1: %q", len(verifies), verifies)
	}
	if !strings.Contains(verifies[0], " userdb=lmtp") {
		t.Errorf("VERIFY does not ask for the userdb record: %q", verifies[0])
	}
	if u := st.sent("USER"); len(u) != 0 {
		t.Errorf("USER sent besides VERIFY: %q", u)
	}
	if n := st.lookups.Load(); n != 0 {
		t.Errorf("backend made %d userdb lookups of its own, want 0", n)
	}
	st.udb.mu.Lock()
	asked := append([]string(nil), st.udb.asked...)
	st.udb.mu.Unlock()
	if len(asked) != 1 || asked[0] != "alice@example.com" {
		t.Errorf("userdb asked %q, want alice@example.com once", asked)
	}
}

// The mailbox and its locks are named by the user yarilo-auth returned, the
// one its userdb was asked for, not by the address's spelling: here
// auth_username_format lowercases the address.
func TestRcptMailboxNamedByTheUserAuthReturned(t *testing.T) {
	st := newTokenStandWith(t, tokenStandOpts{usernameFormat: "%Lu"})
	tok := st.issue(t, "alice@example.com", "s1")
	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("Alice@Example.COM", tok); code(r) != "250" {
		t.Fatalf("mixed-case address with its token: %q", r)
	}
	if r := c.cmd("DATA"); code(r) != "354" {
		t.Fatal(r)
	}
	fmtLine(c, "Subject: x\r\n\r\nbody\r\n.")
	if r := c.line(); code(r) != "250" {
		t.Fatalf("delivery: %q", r)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.uis["Alice@Example.COM"]; ok {
		t.Error("mailbox opened under the address's spelling")
	}
	ui, ok := st.uis["alice@example.com"]
	if !ok {
		t.Fatalf("no mailbox opened under the user auth returned; opened %v", keys(st.uis))
	}
	if ui.SessionID != "s1" {
		t.Errorf("lock owner %q, want the token's warden session s1", ui.SessionID)
	}
}

// Once the token holds, the userdb's answer keeps today's replies: unknown is
// 550 5.1.1, a userdb that cannot answer is 451 4.3.0. Neither is counted as a
// bad token, and the token is retired with the refusal.
func TestRcptUserdbAnswersAfterTheToken(t *testing.T) {
	st := newTokenStand(t)
	st.udb.mu.Lock()
	st.udb.unknown["ghost@example.com"] = true
	st.udb.mu.Unlock()
	invalid := testutil.ToFloat64(metricRcptTokenRefused.WithLabelValues("invalid"))

	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	ghost := st.issue(t, "ghost@example.com", "s1")
	if r := c.rcpt("ghost@example.com", ghost); !strings.HasPrefix(r, "550 5.1.1") {
		t.Errorf("unknown user: %q, want 550 5.1.1", r)
	}
	if st.live(ghost) {
		t.Error("token of a recipient the userdb does not know left live")
	}

	st.udb.mu.Lock()
	st.udb.failing = true
	st.udb.mu.Unlock()
	alice := st.issue(t, "alice@example.com", "s2")
	if r := c.rcpt("alice@example.com", alice); !strings.HasPrefix(r, "451 4.3.0") {
		t.Errorf("userdb down: %q, want 451 4.3.0", r)
	}
	if st.live(alice) {
		t.Error("token of a recipient the userdb could not answer for left live")
	}
	if d := testutil.ToFloat64(metricRcptTokenRefused.WithLabelValues("invalid")) - invalid; d != 0 {
		t.Errorf("userdb answers counted %v times as a bad token", d)
	}

	// A bad token is refused before the userdb is asked.
	st.udb.mu.Lock()
	st.udb.failing = false
	n := len(st.udb.asked)
	st.udb.mu.Unlock()
	if r := c.rcpt("alice@example.com", strings.Repeat("0", len(alice))); !strings.HasPrefix(r, "550 5.7.1") {
		t.Errorf("bad token: %q, want 550 5.7.1", r)
	}
	st.udb.mu.Lock()
	defer st.udb.mu.Unlock()
	if len(st.udb.asked) != n {
		t.Error("userdb asked for a recipient whose token did not hold")
	}
}

// A yarilo-auth that answers VERIFY without the userdb record, as one from
// before the single exchange does during a rollout, delivers nothing: 451, a
// line in the log, and no second request to fetch the record.
func TestRcptRefusedWhenAuthAnswersWithoutTheRecord(t *testing.T) {
	st := newTokenStandWith(t, tokenStandOpts{oldAuth: true})
	tok := st.issue(t, "alice@example.com", "s1")
	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("alice@example.com", tok); !strings.HasPrefix(r, "451 4.3.0") {
		t.Fatalf("old auth: %q, want 451 4.3.0", r)
	}
	if u := st.sent("USER"); len(u) != 0 {
		t.Errorf("fell back to USER: %q", u)
	}
	if n := st.lookups.Load(); n != 0 {
		t.Errorf("fell back to the backend's own lookup %d times", n)
	}
	if v := st.sent("VERIFY"); len(v) != 1 {
		t.Errorf("VERIFY sent %d times, want 1", len(v))
	}
}

// A transaction's tokens are retired all at once, outside the session's lock,
// and retireAll returns when each is answered. Under -race: retiring while a
// RCPT of the same recipient is admitted, many times over.
func TestRcptTokensRetiredAtOnceBesideARcpt(t *testing.T) {
	store := authtoken.New(time.Minute)
	t.Cleanup(store.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	authLn, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go protocol.NewServer(nil, protocol.WithTokenStore(store), //nolint:errcheck
		protocol.WithUserdb(&standUserdb{unknown: map[string]bool{}})).Serve(ctx, authLn)

	inner, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pl := &loginproto.PreambleListener{ReadTimeout: 5 * time.Second, Listener: inner, AuthAddr: authLn.Addr().String(),
		AuthClient: authrelay.OptionsFrom(config.Defaults().AuthClient), ExpectedService: "lmtp", RecipientTokens: true}
	t.Cleanup(func() { pl.Close() }) //nolint:errcheck
	go func() {
		cl, err := new(net.Dialer).DialContext(ctx, "tcp", inner.Addr().String())
		if err != nil {
			return
		}
		_, _ = cl.Write([]byte("YARILO\tADDR=192.0.2.1\n"))
		<-ctx.Done()
		cl.Close() //nolint:errcheck
	}()
	conn, err := pl.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck
	pc := loginproto.UnwrapPreambleConn(conn)
	if pc == nil {
		t.Fatal("no preamble connection")
	}
	toks := newRcptTokens(pc)
	t.Cleanup(toks.close)

	const rounds = 20
	users := []string{"u1@example.com", "u2@example.com", "u3@example.com", "u4@example.com", "u5@example.com"}
	for range rounds {
		issued := map[string]string{}
		for _, u := range users {
			tok, err := store.Issue(u, "s", "lmtp")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := toks.verify(u, u, tok); err != nil {
				t.Fatalf("verify %s: %v", u, err)
			}
			issued[u] = tok
		}
		again, err := store.Issue(users[0], "s", "lmtp")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); toks.retireAll() }()
		go func() { defer wg.Done(); _, _ = toks.verify(users[0], users[0], again) }()
		wg.Wait()
		// retireAll has returned: every token it took is retired by now,
		// not after.
		for u, tok := range issued {
			if _, _, _, ok := store.Validate(tok); ok {
				t.Fatalf("%s's token live after retireAll returned", u)
			}
		}
		toks.retireAll()
		if _, _, _, ok := store.Validate(again); ok {
			t.Fatal("token admitted beside retireAll left live")
		}
	}
}

func fmtLine(c *tokenConn, s string) {
	c.t.Helper()
	if _, err := c.conn.Write([]byte(s + "\r\n")); err != nil {
		c.t.Fatal(err)
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A transaction's tokens are retired in one CONSUME carrying all of them, and
// a transaction with none pending sends none (#2789).
func TestRcptTokensRetiredInOneRequest(t *testing.T) {
	st := newTokenStand(t)
	users := []string{"a1@example.com", "a2@example.com", "a3@example.com"}
	var toks []string
	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	for i, u := range users {
		tok := st.issue(t, u, fmt.Sprintf("s%d", i))
		toks = append(toks, tok)
		if r := c.rcpt(u, tok); code(r) != "250" {
			t.Fatal(r)
		}
	}
	if r := c.cmd("DATA"); code(r) != "354" {
		t.Fatal(r)
	}
	fmtLine(c, "Subject: x\r\n\r\nbody\r\n.")
	for range users {
		if r := c.line(); code(r) != "250" {
			t.Fatalf("delivery: %q", r)
		}
	}
	for i, tok := range toks {
		if st.live(tok) {
			t.Errorf("token %d live after the transaction", i)
		}
	}
	consumes := st.sent("CONSUME")
	if len(consumes) != 1 || len(strings.Fields(consumes[0])) != 2+len(users) {
		t.Fatalf("CONSUME sent %q, want one carrying %d tokens", consumes, len(users))
	}

	c.cmd("RSET")
	c.cmd("RSET")
	if n := len(st.sent("CONSUME")); n != 1 {
		t.Errorf("RSET with nothing pending sent a CONSUME: %d in all", n)
	}
}

// A transaction's tokens go in CONSUMEs of at most consumeChunk each, every
// token retired, so no line outgrows the internal line limit (#2796).
func TestRcptTokensRetiredInChunks(t *testing.T) {
	old := consumeChunk
	consumeChunk = 2
	t.Cleanup(func() { consumeChunk = old })
	st := newTokenStand(t)
	var toks []string
	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	for i := range 5 {
		u := fmt.Sprintf("c%d@example.com", i)
		tok := st.issue(t, u, "s")
		toks = append(toks, tok)
		if r := c.rcpt(u, tok); code(r) != "250" {
			t.Fatal(r)
		}
	}
	c.cmd("RSET")
	for i, tok := range toks {
		if st.live(tok) {
			t.Errorf("token %d live", i)
		}
	}
	consumes := st.sent("CONSUME")
	if len(consumes) != 3 {
		t.Errorf("CONSUME sent %d times, want 3 (2+2+1): %q", len(consumes), consumes)
	}
	for _, l := range consumes {
		if n := len(strings.Fields(l)) - 2; n > 2 {
			t.Errorf("a CONSUME carried %d tokens, over the chunk of 2", n)
		}
	}
}
