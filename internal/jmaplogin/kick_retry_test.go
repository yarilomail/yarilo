package jmaplogin

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

// A kick source that drops the line is dialled again after kick_retry_ms,
// not sooner.
func TestADroppedKickSourceIsDialledAgainAfterThePause(t *testing.T) {
	for _, pause := range []time.Duration{50 * time.Millisecond, 200 * time.Millisecond} {
		t.Run(pause.String(), func(t *testing.T) {
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close() //nolint:errcheck
			var mu sync.Mutex
			var at []time.Time
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					mu.Lock()
					at = append(at, time.Now())
					mu.Unlock()
					_ = c.Close()
				}
			}()
			s := New(Options{Router: StaticRouter{}, Auth: fakeAuth{}, Timing: Timing{KickRetry: pause}})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				s.directorKicks(ctx, Kicks{DirectorAddr: ln.Addr().String(), DirectorDialTimeout: time.Second})
				close(done)
			}()
			dials := func() int { mu.Lock(); defer mu.Unlock(); return len(at) }
			if !eventually(func() bool { return dials() >= 3 }) {
				t.Fatalf("%d dials, want the source dialled again twice", dials())
			}
			cancel()
			<-done
			mu.Lock()
			defer mu.Unlock()
			for i := 1; i < len(at); i++ {
				if gap := at[i].Sub(at[i-1]); gap < pause*9/10 {
					t.Fatalf("dialled again after %v, want at least %v", gap, pause)
				}
			}
		})
	}
}
