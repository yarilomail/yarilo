package warden

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// unblockServer serves state over the wire and returns a client to it.
func unblockServer(t *testing.T, state StateBackend) *Conn {
	t.Helper()
	ln := listenLocal(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go NewServer(0, WithStateBackend(state)).Serve(ctx, ln) //nolint:errcheck
	c := dialWarden(t, ln.Addr().String())
	t.Cleanup(c.Close)
	return c
}

func unblockBackends() map[string]func(t *testing.T) StateBackend {
	return map[string]func(t *testing.T) StateBackend{
		"memory": func(*testing.T) StateBackend { return newMemoryBackend(tuning(time.Minute, time.Minute), ConnLimits{}) },
		"redis": func(t *testing.T) StateBackend {
			rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { rdb.Close() })
			return NewRedisBackend(rdb, "t:", "t:events:", tuning(time.Minute, time.Minute), ConnLimits{})
		},
	}
}

// An unblock by address takes that address's penalty away and says what it
// held; another address keeps its own, and a second unblock finds nothing.
func TestUnblockClearsOneAddressPenalty(t *testing.T) {
	for name, mk := range unblockBackends() {
		t.Run(name, func(t *testing.T) {
			c := unblockServer(t, mk(t))
			if err := c.PenaltyUpdate("203.0.113.7", 3); err != nil {
				t.Fatal(err)
			}
			if err := c.PenaltyUpdate("203.0.113.8", 2); err != nil {
				t.Fatal(err)
			}
			penalty, counters, err := c.Unblock("203.0.113.7", "")
			if err != nil || penalty != 3 || counters != 0 {
				t.Fatalf("Unblock = %d, %d, %v; want 3, 0, nil", penalty, counters, err)
			}
			for ip, want := range map[string]int{"203.0.113.7": 0, "203.0.113.8": 2} {
				if n, err := c.PenaltyLookup(ip); err != nil || n != want {
					t.Errorf("penalty of %s after the unblock = %d, %v; want %d", ip, n, err, want)
				}
			}
			if penalty, _, err := c.Unblock("203.0.113.7", ""); err != nil || penalty != 0 {
				t.Errorf("second unblock = %d, %v; want 0 and no error", penalty, err)
			}
		})
	}
}

// leak registers a session for user@ip and then drops its record, as a pod
// that died without DISCONNECT leaves it: the counters keep the connection.
func leak(t *testing.T, rdb *redis.Client, b StateBackend, id, user, ip string) {
	t.Helper()
	if ok, err := b.SessionConnect(id, user, ip, "imap"); !ok || err != nil {
		t.Fatalf("connect %s: %v %v", user, ok, err)
	}
	if err := rdb.Del(context.Background(), "t:sess:"+id).Err(); err != nil {
		t.Fatal(err)
	}
}

// An unblock by user takes that user's leaked counters, per address and from
// every address, down to the live sessions. A user whose name starts with the
// first one's keeps its leak, and a live session keeps its slot.
func TestUnblockReconcilesOnlyThatUsersCounters(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { rdb.Close() })
	b := NewRedisBackend(rdb, "t:", "t:events:", tuning(time.Minute, time.Minute), ConnLimits{})
	const user = "u[1]*@d00001.test"
	leak(t, rdb, b, "s1", user, "192.0.2.1")
	leak(t, rdb, b, "s2", user, "192.0.2.2")
	if ok, err := b.SessionConnect("s3", user, "192.0.2.1", "imap"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	// A pattern without quoting would miss the user's own keys ([1] is a
	// class); a user whose name starts with this one's is matched by the
	// pattern and must be left alone.
	leak(t, rdb, b, "o1", "ux1@d00001.test", "192.0.2.1")
	leak(t, rdb, b, "o2", user+"@x", "192.0.2.1")

	c := unblockServer(t, b)
	_, counters, err := c.Unblock("", user)
	if err != nil {
		t.Fatal(err)
	}
	// Two leaked connections, each counted per address and from every address.
	if counters != 4 {
		t.Errorf("counters taken off = %d, want 4", counters)
	}
	d, err := b.Dump()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, cs := range d.Counters {
		got[cs.UserIP] = cs.Counter
	}
	for userIP, want := range map[string]int{
		user + "@192.0.2.1":         1, // the live session
		user + "@192.0.2.2":         0,
		"ux1@d00001.test@192.0.2.1": 1,
		user + "@x@192.0.2.1":       1,
	} {
		if got[userIP] != want {
			t.Errorf("counter %s = %d, want %d (all: %v)", userIP, got[userIP], want, got)
		}
	}
	if _, counters, err := c.Unblock("", user); err != nil || counters != 0 {
		t.Errorf("second unblock = %d, %v; want 0 and no error", counters, err)
	}
}

// In memory a counter and its sessions move together, so there is never a
// leak to take off.
func TestUnblockByUserInMemoryFindsNothing(t *testing.T) {
	c := unblockServer(t, newMemoryBackend(tuning(time.Minute, time.Minute), ConnLimits{}))
	if err := c.Connect("s1", "u1@d00001.test", "192.0.2.1", "imap"); err != nil {
		t.Fatal(err)
	}
	if _, counters, err := c.Unblock("", "u1@d00001.test"); err != nil || counters != 0 {
		t.Errorf("Unblock = %d, %v; want 0 and no error", counters, err)
	}
}

// A line with neither an address nor a user is refused, and the client
// refuses an argument that would split the protocol line.
func TestUnblockRefusesAnEmptyOrSplittingRequest(t *testing.T) {
	c := unblockServer(t, newMemoryBackend(tuning(time.Minute, time.Minute), ConnLimits{}))
	if _, _, err := c.Unblock("", ""); err == nil || !strings.Contains(err.Error(), "needs an address") {
		t.Errorf("empty unblock = %v, want the server's refusal", err)
	}
	for _, bad := range []string{"u1\t@d", "u1\n@d", "u1\r@d"} {
		if _, _, err := c.Unblock("", bad); err == nil {
			t.Errorf("Unblock(%q) went out", bad)
		}
	}
	// The connection still answers after the refusals.
	if _, _, err := c.Unblock("192.0.2.9", ""); err != nil {
		t.Errorf("unblock after the refusals: %v", err)
	}
}

// A state store that fails is a FAIL line, not zeros that read as "nothing
// was blocked".
func TestUnblockReportsAStoreFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { rdb.Close() })
	c := unblockServer(t, NewRedisBackend(rdb, "t:", "t:events:", tuning(time.Minute, time.Minute), ConnLimits{}))
	mr.Close()
	for _, args := range [][2]string{{"192.0.2.1", ""}, {"", "u1@d00001.test"}} {
		if _, _, err := c.Unblock(args[0], args[1]); err == nil {
			t.Errorf("Unblock(%q, %q) with Redis down = nil error", args[0], args[1])
		}
	}
}

// A counter the reconcile script cannot read fails the unblock: a user whose
// counters were not all brought down is not reported as clean.
func TestUnblockReportsACounterItCouldNotReconcile(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { rdb.Close() })
	b := NewRedisBackend(rdb, "t:", "t:events:", tuning(time.Minute, time.Minute), ConnLimits{})
	if err := rdb.HSet(context.Background(), "t:"+cntPrefix+"imap/u1@d00001.test@192.0.2.1", "x", "1").Err(); err != nil {
		t.Fatal(err)
	}
	c := unblockServer(t, b)
	if _, _, err := c.Unblock("", "u1@d00001.test"); err == nil {
		t.Error("Unblock over an unreadable counter = nil error")
	}
}
