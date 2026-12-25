package lockstest

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// A hold past its TTL is kept on a WarmServer client when no dial completes
// in a renewal's window, and lost on a client whose renewals dial.
func TestAWarmClientRenewsWithoutADial(t *testing.T) {
	const ttl = 300 * time.Millisecond
	for _, tc := range []struct {
		name     string
		warm     bool
		wantLost bool
	}{{"warm", true, false}, {"cold", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			sock := ServerSocket(t)
			var stalled atomic.Bool
			dial := func(ctx context.Context) (net.Conn, error) {
				if stalled.Load() {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return locks.DialUnix(sock)(ctx)
			}
			var l locks.Locker
			if tc.warm {
				l = warmDialer(t, dial)()
			} else {
				c, err := locks.NewClient(context.Background(), dial)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				l = c
			}
			h, err := locks.Take(locks.WithSite(context.Background(), "test"), l, "test:warm", locks.Owner("a@example.com", "s1"), ttl, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			stalled.Store(true)
			lost := false
			select {
			case <-h.Lost():
				lost = true
			case <-time.After(4 * ttl):
			}
			stalled.Store(false)
			_ = h.Release()
			if lost != tc.wantLost {
				t.Fatalf("hold lost: %v, want %v (%v)", lost, tc.wantLost, h.Err())
			}
		})
	}
}
