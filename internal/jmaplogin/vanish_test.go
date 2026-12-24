package jmaplogin

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
)

// blackhole stands between the proxy and a backend. Until kill it passes
// bytes both ways; after it, it drops every byte and closes nothing, and a new
// connection is accepted and left silent: a pod that went away without FIN or
// RST, as a forced delete leaves it.
type blackhole struct {
	ln   net.Listener
	dead atomic.Bool
	mu   sync.Mutex
	held []net.Conn
	// pongs gets a signal for every WebSocket pong frame the backend sends.
	pongs chan struct{}
}

func newBlackhole(t *testing.T, target string) *blackhole {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &blackhole{ln: ln, pongs: make(chan struct{}, 64)}
	t.Cleanup(func() {
		_ = ln.Close()
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, c := range b.held {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b.hold(c)
			if b.dead.Load() {
				go func() { _, _ = io.Copy(io.Discard, c) }()
				continue
			}
			up, err := new(net.Dialer).DialContext(context.Background(), "tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			b.hold(up)
			go b.pipe(up, c, false)
			go b.pipe(c, up, true)
		}
	}()
	return b
}

func (b *blackhole) hold(c net.Conn) {
	b.mu.Lock()
	b.held = append(b.held, c)
	b.mu.Unlock()
}

// pipe copies src to dst while the backend lives and drops it after. From the
// backend, an unmasked pong frame (0x8A) is signalled on pongs.
func (b *blackhole) pipe(dst, src net.Conn, fromBackend bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		if b.dead.Load() {
			continue
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return
		}
		if fromBackend && n > 0 && buf[0] == 0x8A {
			select {
			case b.pongs <- struct{}{}:
			default:
			}
		}
	}
}

func (b *blackhole) addr() string { return b.ln.Addr().String() }

func (b *blackhole) kill() { b.dead.Store(true) }
