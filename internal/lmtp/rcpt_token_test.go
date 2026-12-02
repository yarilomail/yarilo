package lmtp

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/authtoken"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// tokenStand is a backend LMTP behind the preamble listener, with the auth
// server whose tokens admit its recipients (#2724).
type tokenStand struct {
	store *authtoken.Store
	addr  string

	mu  sync.Mutex
	uis map[string]*mailbox.UserInfo // the UserInfo each recipient was delivered with
}

func newTokenStand(t *testing.T) *tokenStand {
	t.Helper()
	st := &tokenStand{store: authtoken.New(time.Minute), uis: map[string]*mailbox.UserInfo{}}
	t.Cleanup(st.store.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	authLn, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go protocol.NewServer(nil, protocol.WithTokenStore(st.store)).Serve(ctx, authLn) //nolint:errcheck

	dir := t.TempDir()
	srv := New(testOpts(Options{
		Hostname: "lmtp.test",
		Config:   config.LMTPProtocolConfig{ReadTimeout: 5, WriteTimeout: 5},
		Mailbox:  maildir.New(),
		Index:    fileindex.New(),
		Resolver: &mailbox.Resolver{Root: dir, HomeTemplate: "%d/%n"},
		UserdbLookup: func(_ context.Context, user string) (*mailbox.UserInfo, error) {
			ui := &mailbox.UserInfo{Username: user, Home: filepath.Join(dir, user), Driver: "maildir"}
			st.mu.Lock()
			st.uis[user] = ui
			st.mu.Unlock()
			return ui, nil
		},
		AuthAddr: authLn.Addr().String(),
	}))
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() { _ = srv.Serve(ln) }()
	st.addr = ln.Addr().String()
	return st
}

func (st *tokenStand) issue(t *testing.T, user, session string) string {
	t.Helper()
	tok, err := st.store.Issue(user, session, "lmtp")
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// live reports whether tok still admits anything, waiting a little for a
// retirement that runs after the reply.
func (st *tokenStand) live(tok string) bool {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, _, _, ok := st.store.Validate(tok); !ok {
			return false
		}
		if time.Now().After(deadline) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// tokenConn is one connection from lmtp-login: preamble, greeting, LHLO.
type tokenConn struct {
	t    *testing.T
	conn net.Conn
	sc   *bufio.Scanner
	caps []string
}

func (st *tokenStand) dial(t *testing.T) *tokenConn {
	t.Helper()
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", st.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "YARILO\tADDR=192.0.2.1\n")
	c := &tokenConn{t: t, conn: conn, sc: bufio.NewScanner(conn)}
	c.line() // 220
	fmt.Fprintf(conn, "LHLO login.test\r\n")
	for {
		l := c.line()
		c.caps = append(c.caps, l[4:])
		if strings.HasPrefix(l, "250 ") {
			break
		}
	}
	return c
}

func (c *tokenConn) line() string {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck
	if !c.sc.Scan() {
		c.t.Fatalf("connection ended: %v", c.sc.Err())
	}
	return c.sc.Text()
}

func (c *tokenConn) cmd(format string, args ...any) string {
	c.t.Helper()
	fmt.Fprintf(c.conn, format+"\r\n", args...)
	return c.line()
}

func (c *tokenConn) rcpt(to, tok string) string {
	c.t.Helper()
	if tok == "" {
		return c.cmd("RCPT TO:<%s>", to)
	}
	return c.cmd("RCPT TO:<%s> XYARILOTOKEN=%s", to, tok)
}

// data sends a body and reads n per-recipient replies.
func (c *tokenConn) data(n int) []string {
	c.t.Helper()
	c.cmd("DATA")
	fmt.Fprintf(c.conn, "Subject: t\r\n\r\nbody\r\n.\r\n")
	var out []string
	for range n {
		out = append(out, c.line())
	}
	return out
}

func code(reply string) string {
	if len(reply) < 3 {
		return reply
	}
	return reply[:3]
}

// The listener lmtp-login reaches advertises the parameter; one without the
// preamble neither advertises nor takes it.
func TestRcptTokenAdvertisedOnThePreambleListenerOnly(t *testing.T) {
	st := newTokenStand(t)
	c := st.dial(t)
	found := false
	for _, cp := range c.caps {
		if cp == "XYARILOTOKEN" {
			found = true
		}
	}
	if !found {
		t.Errorf("preamble listener does not advertise XYARILOTOKEN: %v", c.caps)
	}

	srv := New(testOpts(Options{Hostname: "lmtp.test", Config: config.LMTPProtocolConfig{ReadTimeout: 5, WriteTimeout: 5}, Mailbox: maildir.New(), Index: fileindex.New(), Resolver: &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"}}))
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() { _ = srv.Serve(ln) }()
	conn, sc := dialLMTP(t, ln.Addr().String())
	fmt.Fprintf(conn, "LHLO mta.test\r\n")
	for sc.Scan() {
		if strings.Contains(sc.Text(), "XYARILOTOKEN") {
			t.Errorf("plain listener advertises %q", sc.Text())
		}
		if strings.HasPrefix(sc.Text(), "250 ") {
			break
		}
	}
	fmt.Fprintf(conn, "MAIL FROM:<a@ext.test>\r\n")
	sc.Scan()
	fmt.Fprintf(conn, "RCPT TO:<alice@example.com> XYARILOTOKEN=abc\r\n")
	sc.Scan()
	if !strings.HasPrefix(sc.Text(), "500 ") {
		t.Errorf("plain listener answered the parameter with %q, want 500", sc.Text())
	}
}

// Each recipient is admitted by its own token only: none, another user's, or
// one already used are refused, a bad one among good ones fails alone, and the
// warden session of the token owns the recipient's locks.
func TestRcptTokenAdmitsItsOwnRecipient(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	st := newTokenStand(t)
	alice := st.issue(t, "alice@example.com", "sess-alice")
	bob := st.issue(t, "bob@example.com", "sess-bob")
	carol := st.issue(t, "carol@example.com", "sess-carol")

	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("dave@example.com", ""); code(r) != "550" {
		t.Errorf("no token: %q, want 550", r)
	}
	if r := c.rcpt("alice@example.com", bob); code(r) != "550" {
		t.Errorf("another user's token: %q, want 550", r)
	}
	if !st.live(bob) {
		t.Error("a token refused for another recipient was retired; it is still its own user's")
	}
	c.cmd("RSET")

	// A fresh connection: the refusals above count toward the limit.
	c = st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("alice@example.com", alice); code(r) != "250" {
		t.Fatalf("alice with her token: %q", r)
	}
	if r := c.rcpt("erin@example.com", ""); code(r) != "550" {
		t.Errorf("bad recipient among good ones: %q, want 550", r)
	}
	if r := c.rcpt("carol@example.com", carol); code(r) != "250" {
		t.Fatalf("carol with her token: %q", r)
	}
	for i, r := range c.data(2) {
		if code(r) != "250" {
			t.Errorf("delivery %d: %q", i, r)
		}
	}
	if st.live(alice) || st.live(carol) {
		t.Error("a token still admits after its recipient was answered")
	}
	st.mu.Lock()
	if got := st.uis["alice@example.com"].SessionID; got != "sess-alice" {
		t.Errorf("alice's delivery ran under %q, want her warden session", got)
	}
	if got := st.uis["carol@example.com"].SessionID; got != "sess-carol" {
		t.Errorf("carol's delivery ran under %q, want her warden session", got)
	}
	st.mu.Unlock()

	// The same token again, on the same connection.
	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("alice@example.com", alice); code(r) != "550" {
		t.Errorf("a used token: %q, want 550", r)
	}
	c.cmd("QUIT")

	for _, tok := range []string{alice, bob, carol} {
		if strings.Contains(logs.String(), tok) {
			t.Fatalf("a token reached the log")
		}
	}
}

// A verified token is retired on RSET and on a dropped connection, not only
// after its recipient's reply.
func TestRcptTokenRetiredOnResetAndDrop(t *testing.T) {
	st := newTokenStand(t)
	onReset := st.issue(t, "alice@example.com", "s1")
	onDrop := st.issue(t, "bob@example.com", "s2")

	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("alice@example.com", onReset); code(r) != "250" {
		t.Fatal(r)
	}
	c.cmd("RSET")
	if st.live(onReset) {
		t.Error("RSET left a verified token live")
	}

	c.cmd("MAIL FROM:<a@ext.test>")
	if r := c.rcpt("bob@example.com", onDrop); code(r) != "250" {
		t.Fatal(r)
	}
	c.conn.Close()
	if st.live(onDrop) {
		t.Error("a dropped connection left a verified token live")
	}
}

// A connection that proves nothing is not kept: closed after a few recipients
// refused for their token, and when idle with none admitted.
func TestRcptTokenUnprovenConnectionClosed(t *testing.T) {
	st := newTokenStand(t)
	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	for i := 1; i < maxTokenRefusals; i++ {
		if r := c.rcpt("alice@example.com", ""); code(r) != "550" {
			t.Fatalf("refusal %d: %q", i, r)
		}
	}
	if r := c.rcpt("alice@example.com", ""); code(r) != "421" {
		t.Fatalf("refusal at the limit: %q, want 421", r)
	}
	c.conn.SetReadDeadline(time.Now().Add(2 * time.Second)) //nolint:errcheck
	fmt.Fprintf(c.conn, "NOOP\r\n")
	if c.sc.Scan() {
		t.Errorf("the connection answered %q after the limit", c.sc.Text())
	}

	prev := unprovenIdle.Load()
	unprovenIdle.Store(int64(100 * time.Millisecond))
	t.Cleanup(func() { unprovenIdle.Store(prev) })
	idle := st.dial(t)
	idle.conn.SetReadDeadline(time.Now().Add(2 * time.Second)) //nolint:errcheck
	if idle.sc.Scan() {
		t.Errorf("an idle unproven connection said %q", idle.sc.Text())
	}
	if err := idle.sc.Err(); err != nil && strings.Contains(err.Error(), "timeout") {
		t.Error("an idle unproven connection was kept open")
	}
}

// lockedBuffer is a log sink the server's goroutines write while the test
// reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
