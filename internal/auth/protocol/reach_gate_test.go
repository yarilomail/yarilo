package protocol

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// A backend that did not answer is skipped until the hold passes; then one
// lookup goes as the probe and the rest keep skipping; any answer, an error
// the backend gave included, ends the hold.
func TestReachGateHoldsAnUnreachableBackend(t *testing.T) {
	holdFor(t, 40*time.Millisecond)
	g := &reachGate{}
	if !g.admit() {
		t.Fatal("a backend never seen is held")
	}
	g.settle("passdb", fmt.Errorf("dial: %w", ErrUnreachable))
	if g.admit() {
		t.Fatal("admitted right after failing as unreachable")
	}
	time.Sleep(50 * time.Millisecond)
	if !g.admit() {
		t.Fatal("no probe after the hold")
	}
	if g.admit() {
		t.Fatal("a second lookup went with the probe")
	}
	g.settle("passdb", errors.New("syntax error"))
	for i := range 2 {
		if !g.admit() {
			t.Fatalf("lookup %d held after an answer: an error the backend gave ends the hold", i+1)
		}
	}
	var none *reachGate
	if !none.admit() {
		t.Fatal("a backend without a gate is held")
	}
	if gateFor(struct{}{}) != nil {
		t.Fatal("a value that is not a pointer got a gate")
	}
}

// The hold follows its setting: 100 ms after a backend failed, a 40 ms hold
// lets the probe through and a 300 ms hold still skips.
func TestReachGateHoldFollowsTheSetting(t *testing.T) {
	for _, c := range []struct {
		hold  time.Duration
		admit bool
	}{{40 * time.Millisecond, true}, {300 * time.Millisecond, false}} {
		holdFor(t, c.hold)
		g := &reachGate{}
		g.settle("passdb", fmt.Errorf("dial: %w", ErrUnreachable))
		time.Sleep(100 * time.Millisecond)
		if got := g.admit(); got != c.admit {
			t.Errorf("hold %v: admitted %v after 100 ms, want %v", c.hold, got, c.admit)
		}
	}
}

// Of many lookups at once on a held backend, one is the probe.
func TestReachGateLetsOneProbeThrough(t *testing.T) {
	holdFor(t, time.Hour)
	g := &reachGate{down: true, probeAt: time.Now()}
	var mu sync.Mutex
	admitted := 0
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if g.admit() {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if admitted != 1 {
		t.Errorf("%d lookups admitted at once, want the one probe", admitted)
	}
}

// stallDB is a passdb and a userdb whose query reads the request, as the
// stand's are: alice..u49 with password pw, IMAP on unless switched off.
// Taken down, every lookup waits stall, as a query on a database that drops
// packets waits its deadline, and fails as unreachable.
type stallDB struct {
	mu      sync.Mutex
	down    bool
	stall   time.Duration
	imapOff map[string]bool
	calls   int
}

func (d *stallDB) state() (bool, time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return d.down, d.stall
}

func (d *stallDB) Authenticate(req *Request) (Result, error) {
	if down, stall := d.state(); down {
		time.Sleep(stall)
		return ResultTempFail, fmt.Errorf("query: %w", ErrUnreachable)
	}
	if req.Password != "pw" {
		return ResultFail, nil
	}
	req.Fields.Set("user", req.Username)
	return ResultOK, nil
}

func (d *stallDB) Lookup(username string) (*UserInfo, error) {
	return d.LookupFor(username, sqlvars.Vars{})
}

func (d *stallDB) LookupFor(username string, v sqlvars.Vars) (*UserInfo, error) {
	if down, stall := d.state(); down {
		time.Sleep(stall)
		return nil, fmt.Errorf("query: %w", ErrUnreachable)
	}
	d.mu.Lock()
	off := d.imapOff[username]
	d.mu.Unlock()
	if v.Service == "imap" && off {
		return nil, nil
	}
	return &UserInfo{Username: username, Home: "/h/" + username}, nil
}

func (d *stallDB) UsesRequest() bool { return true }

func (d *stallDB) set(down bool, off map[string]bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.down = down
	if off != nil {
		d.imapOff = off
	}
}

// stallServer serves db as passdb and userdb behind cache, with the stand's
// 2 s internal failure delay.
func stallServer(t *testing.T, db *stallDB, cache *Cache) string {
	t.Helper()
	srv := NewServer([]Passdb{db}, WithUserdb(db), WithCache(cache),
		WithFailureDelay(0), WithInternalFailureDelay(2*time.Second))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck
	time.Sleep(20 * time.Millisecond)
	return addr
}

// The userdb rule of a login asks the userdb every time: a rule switched off
// refuses the next login; while the userdb answers, what it says is stored,
// so in an outage a login it allowed is answered from the record and one it
// refused finds none and gets a temporary failure.
func TestTheUserdbRuleTakesTheOutageWindow(t *testing.T) {
	holdFor(t, time.Hour)
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		db := &stallDB{stall: 10 * time.Millisecond}
		cache := mk(time.Millisecond, 0)
		cache.SetOutageTTL(time.Hour)
		conn, sc := dialAndHandshake(t, stallServer(t, db, cache))
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(20 * time.Second)) //nolint:errcheck // a temporary failure waits the 2 s delay
		for _, u := range []string{"alice", "bob"} {
			if r := outageAuth(t, conn, sc, 1, "PLAIN", outagePlain(u, "pw")); !strings.HasPrefix(r, "OK\t") {
				t.Fatalf("%s with the database up: %q", u, r)
			}
		}
		// bob's IMAP is switched off in the userdb: the next login is refused
		// as a wrong password is, and his record goes.
		db.set(false, map[string]bool{"bob": true})
		if r := outageAuth(t, conn, sc, 2, "PLAIN", outagePlain("bob", "pw")); !strings.HasPrefix(r, "FAIL\t2") || strings.Contains(r, tempFail) {
			t.Fatalf("bob after the rule went off: %q, want a refusal", r)
		}
		time.Sleep(5 * time.Millisecond)
		db.set(true, nil)
		if r := outageAuth(t, conn, sc, 3, "PLAIN", outagePlain("alice", "pw")); !strings.HasPrefix(r, "OK\t3\tuser=alice") {
			t.Errorf("alice in the outage: %q, want OK from the window", r)
		}
		if r := outageAuth(t, conn, sc, 4, "PLAIN", outagePlain("bob", "pw")); !strings.HasPrefix(r, "FAIL\t4\t"+tempFail) {
			t.Errorf("bob in the outage: %q, want a temporary failure, never his old record", r)
		}
	})
}

// loginLoad runs workers clients, each logging in its own account in a loop
// over its own connection, for d; it returns each login's duration and reply.
func loginLoad(t *testing.T, addr string, workers int, d time.Duration) (durs []time.Duration, oks int) {
	t.Helper()
	type res struct {
		d  time.Duration
		ok bool
	}
	var mu sync.Mutex
	var all []res
	stop := time.Now().Add(d)
	var wg sync.WaitGroup
	for w := range workers {
		conn, sc := dialAndHandshake(t, addr)
		t.Cleanup(func() { conn.Close() })
		wg.Add(1)
		go func(conn net.Conn, sc *bufio.Scanner, user string) {
			defer wg.Done()
			conn.SetDeadline(time.Now().Add(d + 30*time.Second)) //nolint:errcheck
			for id := 1; time.Now().Before(stop); id++ {
				start := time.Now()
				fmt.Fprintf(conn, "AUTH\t%d\tPLAIN\tservice=imap\trip=10.0.0.%d\tlip=10.0.1.1\tresp=%s\n", id, w%200+1, outagePlain(user, "pw"))
				if !sc.Scan() {
					return
				}
				r := sc.Text()
				mu.Lock()
				all = append(all, res{time.Since(start), strings.HasPrefix(r, "OK\t")})
				mu.Unlock()
			}
		}(conn, sc, fmt.Sprintf("u%d", w))
	}
	wg.Wait()
	for _, r := range all {
		durs = append(durs, r.d)
		if r.ok {
			oks++
		}
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	return durs, oks
}

// 50 clients on a database that drops packets, every entry expired and
// inside the outage window: past the first probe each login is answered from
// the window well under a second, and as many logins are served as with the
// database up, not one per stalled query. Only the first wave, the lookups
// already sent when the database went, and the probes, one a hold, wait the
// stall.
func TestFiftyClientsOnADatabaseThatDropsPackets(t *testing.T) {
	const workers = 50
	const stall = 500 * time.Millisecond
	holdFor(t, time.Second)
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		db := &stallDB{stall: stall}
		cache := mk(200*time.Millisecond, 0)
		cache.SetOutageTTL(time.Hour)
		addr := stallServer(t, db, cache)

		upDurs, upOK := loginLoad(t, addr, workers, 2*time.Second)
		if upOK != len(upDurs) || upOK == 0 {
			t.Fatalf("database up: %d of %d logins OK", upOK, len(upDurs))
		}
		time.Sleep(250 * time.Millisecond) // every entry expired, inside the window
		db.set(true, nil)
		downDurs, downOK := loginLoad(t, addr, workers, 2*time.Second)

		slow := 0
		for _, d := range downDurs {
			if d >= stall/2 {
				slow++
			}
		}
		t.Logf("database up: %d logins in 2 s; dropping: %d logins, %d OK, %d slow, p50 %v, p99 %v",
			len(upDurs), len(downDurs), downOK, slow, downDurs[len(downDurs)/2], downDurs[len(downDurs)*99/100])
		if downOK != len(downDurs) {
			t.Errorf("dropping: %d of %d logins OK, want every one from the window", downOK, len(downDurs))
		}
		// The first wave is one login per client; then one probe a 1 s hold
		// over 2 s.
		if slow > workers+3 {
			t.Errorf("%d logins waited the stall, want only the first wave and the probes", slow)
		}
		if p99 := downDurs[len(downDurs)*99/100]; p99 >= 100*time.Millisecond {
			t.Errorf("p99 %v, want well under a second", p99)
		}
		if len(downDurs)*10 < len(upDurs) {
			t.Errorf("dropping served %d logins against %d with the database up, want the same order", len(downDurs), len(upDurs))
		}
	})
}
