package authclient

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

type fixedBroadcast struct{ applied, known int }

func (f fixedBroadcast) Broadcast(context.Context, []string, uint32) (int, int, error) {
	return f.applied, f.known, nil
}

// CACHE-FLUSH's answer carries the replica count when yarilo-auth shares the
// flush, and none when it runs alone (#2789).
func TestCacheFlushReplicas(t *testing.T) {
	for _, tc := range []struct {
		name   string
		b      protocol.FlushBroadcaster
		shared bool
	}{{"alone", nil, false}, {"shared", fixedBroadcast{1, 2}, true}} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []protocol.MasterServerOption{protocol.WithMasterCache(protocol.NewCache(1<<20, time.Hour, 0))}
			if tc.b != nil {
				opts = append(opts, protocol.WithMasterFlushBroadcast(tc.b))
			}
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			go protocol.NewMasterServer(nil, opts...).Serve(ctx, ln) //nolint:errcheck
			c, err := DialContext(ctx, ln.Addr().String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() }) //nolint:errcheck
			r, err := c.CacheFlushReplicas(ctx, []string{"alice@example.com"})
			if err != nil {
				t.Fatal(err)
			}
			if r.Shared != tc.shared || (tc.shared && (r.Applied != 1 || r.Known != 2)) {
				t.Errorf("result %+v", r)
			}
		})
	}
}
