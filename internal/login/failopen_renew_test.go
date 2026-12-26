package login

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	yauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/yarilomail/yarilo/v2/internal/warden"
)

// cutLink is a TCP relay to a warden that a test can cut and restore, which is
// what an unreachable warden looks like to its clients.
type cutLink struct {
	addr, to string
	mu       sync.Mutex
	down     bool
	conns    []net.Conn
}

func startCutLink(t *testing.T, to string) *cutLink {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &cutLink{addr: ln.Addr().String(), to: to}
	t.Cleanup(func() { ln.Close(); l.cut() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.mu.Lock()
			if l.down {
				l.mu.Unlock()
				c.Close()
				continue
			}
			w, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", l.to)
			if err != nil {
				l.mu.Unlock()
				c.Close()
				continue
			}
			l.conns = append(l.conns, c, w)
			l.mu.Unlock()
			go func() { _, _ = io.Copy(w, c); w.Close() }()
			go func() { _, _ = io.Copy(c, w); c.Close() }()
		}
	}()
	return l
}

// cut drops every relayed connection and refuses new ones.
func (l *cutLink) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = true
	for _, c := range l.conns {
		c.Close()
	}
	l.conns = nil
}

func (l *cutLink) restore() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = false
}

func imapSessions(srv *warden.Server, user string) int {
	n := 0
	for _, s := range srv.Sessions() {
		if s.Service == "imap" && s.User == user {
			n++
		}
	}
	return n
}

// A session let in while the warden was unreachable is counted no later than
// one renewal interval after the warden is back, and released on close (#2820).
func TestASessionLetInWithoutTheWardenIsCountedWhenItReturns(t *testing.T) {
	const ttl = 600 * time.Millisecond
	wln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wsrv := warden.NewServer(0, warden.WithSessionTTL(ttl), warden.WithSweepInterval(50*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go wsrv.Serve(ctx, wln) //nolint:errcheck
	link := startCutLink(t, wln.Addr().String())

	backendAddr := stubIMAPBackend(t)
	srv := New(testOpts(Options{
		Protocol:       ProtocolIMAP,
		DirectorAddr:   stubDirector(t, backendAddr),
		WardenAddr:     link.addr,
		WardenClient:   warden.PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: time.Minute},
		WardenFailOpen: true,
		AuthAddr:       startStubAuth(t),
		AuthClient:     yauth.OptionsFrom(config.Defaults().AuthClient),
	}))
	t.Cleanup(srv.closeWardenPool)
	// The pool learns the warden's TTL from a CONNECT before the outage.
	if err := srv.wardenClient().Connect("teach", "nobody", "10.9.9.9", "imap"); err != nil {
		t.Fatal(err)
	}
	_ = srv.wardenClient().Disconnect("teach", "nobody", "10.9.9.9", "imap")
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(ln) //nolint:errcheck

	link.cut()
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	rd := bufio.NewReader(conn)
	if g, _ := rd.ReadString('\n'); !strings.HasPrefix(g, "* OK") {
		t.Fatalf("greeting %q", g)
	}
	fmt.Fprintf(conn, "A1 LOGIN alice secret\r\n")
	if r, _ := rd.ReadString('\n'); !strings.HasPrefix(r, "A1 OK") {
		t.Fatalf("login with the warden unreachable: %q, want A1 OK (fail open)", r)
	}
	if n := imapSessions(wsrv, "alice"); n != 0 {
		t.Fatalf("%d sessions while the warden was unreachable", n)
	}

	link.restore()
	deadline := time.Now().Add(ttl/3 + 200*time.Millisecond)
	for imapSessions(wsrv, "alice") != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := imapSessions(wsrv, "alice"); n != 1 {
		t.Fatalf("%d sessions one renewal interval after the warden came back, want 1", n)
	}
	conn.Close()
	deadline = time.Now().Add(2 * time.Second)
	for imapSessions(wsrv, "alice") != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := imapSessions(wsrv, "alice"); n != 0 {
		t.Fatalf("%d sessions after the connection closed, want 0", n)
	}
}
