package protocol

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/yarilomail/yarilo/v2/internal/auth/cacheflush"
)

// Two replicas on one Redis: a CACHE-FLUSH sent to the first removes the
// user's entries on the second, the password entry and the userdb entry
// alike, and the answer counts both replicas (#2789).
func TestCacheFlushReachesTheOtherReplica(t *testing.T) {
	m := miniredis.RunT(t)
	caches := []*Cache{newUserdbCache(time.Hour, 0), newUserdbCache(time.Hour, 0)}
	var addrs []string
	for i, c := range caches {
		rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
		t.Cleanup(func() { rdb.Close() }) //nolint:errcheck
		ch := cacheflush.New(rdb, "t:", fmt.Sprintf("auth-%d", i), c, time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go ch.Run(ctx)
		addrs = append(addrs, serveMasterServer(t, NewMasterServer(nil, WithMasterCache(c), WithMasterFlushBroadcast(ch))))
	}
	probe := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { probe.Close() }) //nolint:errcheck
	deadline := time.Now().Add(5 * time.Second)
	for {
		replicas, _ := probe.ZCard(context.Background(), "t:auth-replicas").Result()
		n, _ := probe.XLen(context.Background(), "t:cache-flush").Result()
		if replicas == 2 && n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("replicas did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // both readers past the marker

	other := caches[1]
	other.Insert("imap\talice@example.com", "alice@example.com", "pw", ResultOK, nil)
	other.insertUserdb(userdbCacheKey(&askedUserdb{}, "alice@example.com", lmtpVars), "alice@example.com", &UserInfo{Username: "alice@example.com"})
	other.Insert("imap\tbob@example.com", "bob@example.com", "pw", ResultOK, nil)

	conn, rd := dialMaster(t, addrs[0])
	drainHandshake(t, rd)
	fmt.Fprintf(conn, "CACHE-FLUSH\t1\talice@example.com\n")
	line, err := rd.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, "replicas=2/2") {
		t.Errorf("answer %q, want replicas=2/2", strings.TrimSpace(line))
	}
	if _, ok := other.Lookup("imap\talice@example.com", "pw"); ok {
		t.Error("the password entry survived on the other replica")
	}
	if _, hit := other.lookupUserdbEntry(userdbCacheKey(&askedUserdb{}, "alice@example.com", lmtpVars), false); hit {
		t.Error("the userdb entry survived on the other replica")
	}
	if _, ok := other.Lookup("imap\tbob@example.com", "pw"); !ok {
		t.Error("a flush of alice removed bob")
	}
}
