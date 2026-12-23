package jmaplogin

import (
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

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

// A connection let in while the warden was unreachable is counted no later
// than one renewal interval after the warden is back (#2820).
func TestAConnectionLetInWithoutTheWardenIsCountedWhenItReturns(t *testing.T) {
	srv, _, addr := startShortWarden(t, warden.ConnLimits{Default: 1})
	link := startCutLink(t, addr)
	pool := warden.NewPool(link.addr, nil, 2, warden.PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: time.Minute})
	t.Cleanup(pool.Close)
	// The pool learns the warden's TTL from a CONNECT before the outage.
	if err := pool.Connect("teach", "nobody", "10.9.9.9", "jmap"); err != nil {
		t.Fatal(err)
	}
	_ = pool.Disconnect("teach", "nobody", "10.9.9.9", "jmap")
	base := startProxy(t, Options{Warden: pool, WardenFailOpen: true})

	link.cut()
	held := keepAliveClient()
	if code := status(t, held, base); code != http.StatusOK {
		t.Fatalf("a connection with the warden unreachable got %d, want 200 (fail open)", code)
	}
	if n := jmapSessions(srv); n != 0 {
		t.Fatalf("%d jmap sessions while the warden was unreachable", n)
	}

	link.restore()
	deadline := time.Now().Add(shortTTL/3 + 200*time.Millisecond)
	for jmapSessions(srv) != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := jmapSessions(srv); n != 1 {
		t.Fatalf("%d jmap sessions one renewal interval after the warden came back, want 1", n)
	}
	held.CloseIdleConnections()
	deadline = time.Now().Add(2 * time.Second)
	for jmapSessions(srv) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := jmapSessions(srv); n != 0 {
		t.Fatalf("%d jmap sessions after the connection closed, want 0", n)
	}
}
