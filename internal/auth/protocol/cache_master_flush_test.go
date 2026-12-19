package protocol

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// switchableUserdb knows alice until she is disabled.
type switchableUserdb struct {
	mu       sync.Mutex
	disabled bool
}

func (u *switchableUserdb) Lookup(username string) (*UserInfo, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if username == "alice" && !u.disabled {
		return &UserInfo{Username: "alice", Home: "/mail/alice"}, nil
	}
	return nil, nil
}

// A master's login as a user is flushed with that user (#2807): once alice is
// disabled and her entries flushed, admin can no longer log in as her, on
// either driver. Flushing the master still removes it too.
func TestCacheFlushOfTargetEndsMasterLogin(t *testing.T) {
	drivers := map[string]func(t *testing.T) *Cache{
		"memory": func(*testing.T) *Cache { return NewCache(1<<20, time.Minute, time.Minute) },
		"redis": func(t *testing.T) *Cache {
			c, _, _ := redisCacheOn(t, miniredis.RunT(t), "k")
			return c
		},
	}
	for name, mk := range drivers {
		t.Run(name, func(t *testing.T) {
			for _, flush := range []string{"alice", "admin"} {
				t.Run("flush "+flush, func(t *testing.T) {
					cache := mk(t)
					udb := &switchableUserdb{}
					srv := NewServer(
						[]Passdb{&credPassdb{"alice", "userpass"}},
						WithMasterUsers(true),
						WithMasterdb([]Passdb{&credPassdb{"admin", "masterpass"}}),
						WithUserdb(udb),
						WithCache(cache),
					)
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					srvLn := listenLocal(t)
					addr := srvLn.Addr().String()
					go srv.Serve(ctx, srvLn) //nolint:errcheck
					time.Sleep(20 * time.Millisecond)
					conn, sc := dialAndHandshake(t, addr)
					defer conn.Close()
					login := func(id int) string {
						t.Helper()
						// alice\0admin\0masterpass
						fmt.Fprintf(conn, "AUTH\t%d\tPLAIN\tservice=imap\tresp=YWxpY2UAYWRtaW4AbWFzdGVycGFzcw==\n", id)
						if !sc.Scan() {
							t.Fatalf("no reply: %v", sc.Err())
						}
						return sc.Text()
					}
					if got := login(1); !strings.HasPrefix(got, "OK\t1\tuser=alice") {
						t.Fatalf("first master login: %q", got)
					}
					udb.mu.Lock()
					udb.disabled = true
					udb.mu.Unlock()
					// The cache still answers for her: what the flush has to end.
					if got := login(2); !strings.HasPrefix(got, "OK\t2") {
						t.Fatalf("cached master login before the flush: %q", got)
					}
					n, err := cache.Flush([]string{flush})
					if err != nil || n == 0 {
						t.Fatalf("flush %s: %d, %v", flush, n, err)
					}
					if got := login(3); !strings.HasPrefix(got, "FAIL\t3") {
						t.Fatalf("master login as a disabled, flushed user: %q", got)
					}
				})
			}
		})
	}
}
