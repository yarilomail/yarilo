package protocol

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// downPassdb knows alice/secret until it is taken down; then every login
// gets err, as a passdb the network cut off does.
type downPassdb struct {
	mu  sync.Mutex
	err error
	exp int64 // a bearer token's expiry, set on the request as the validator does
}

func (p *downPassdb) down(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

func (p *downPassdb) Authenticate(req *Request) (Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return ResultTempFail, p.err
	}
	if req.Username != "alice" || req.Password != "secret" {
		return ResultFail, nil
	}
	req.Fields.Set("user", "alice")
	if req.Bearer && p.exp > 0 {
		req.NotAfter = time.Unix(p.exp, 0)
	}
	return ResultOK, nil
}

// downTokenPassdb is downPassdb as a token validator, so OAUTHBEARER reaches it.
type downTokenPassdb struct{ *downPassdb }

func (downTokenPassdb) OAuth2Failure() (string, string) { return "", "" }

var errCutOff = fmt.Errorf("dial tcp: connection refused: %w", ErrUnreachable)

// outageServer serves db with cache, without failure delays, and returns a
// handshaken connection.
func outageServer(t *testing.T, db Passdb, cache *Cache) (net.Conn, *bufio.Scanner) {
	t.Helper()
	srv := NewServer([]Passdb{db}, WithCache(cache), WithFailureDelay(0), WithInternalFailureDelay(0))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck
	time.Sleep(20 * time.Millisecond)
	conn, sc := dialAndHandshake(t, addr)
	t.Cleanup(func() { conn.Close() })
	return conn, sc
}

func outagePlain(user, pw string) string { return b64("\x00" + user + "\x00" + pw) }

func outageAuth(t *testing.T, conn net.Conn, sc *bufio.Scanner, id int, mech, resp string) string {
	t.Helper()
	// Each request gets its own deadline, above the 2 s failure delay a reply
	// may carry: one set at the handshake would also count the test's own
	// waits between requests.
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "AUTH\t%d\t%s\tservice=imap\tresp=%s\n", id, mech, resp)
	if !sc.Scan() {
		t.Fatalf("no reply: %v", sc.Err())
	}
	return sc.Text()
}

const tempFail = "code=temp_fail"

// While the passdb cannot be reached, a login whose entry has expired but is
// inside the outage window logs in; a wrong password, an unknown user and a
// login past the window get a temporary failure, never a refusal that would
// tell the client its password is wrong.
func TestOutageAnswersFromAnExpiredEntry(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		db := &downPassdb{}
		cache := mk(time.Millisecond, 0)
		cache.SetOutageTTL(time.Hour)
		conn, sc := outageServer(t, db, cache)

		if r := outageAuth(t, conn, sc, 1, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t1\tuser=alice") {
			t.Fatalf("seeding login: %q", r)
		}
		time.Sleep(5 * time.Millisecond)
		db.down(errCutOff)

		for i, tc := range []struct {
			name, user, pw, want string
		}{
			{"right password", "alice", "secret", "OK\t2\tuser=alice"},
			{"wrong password", "alice", "guess", "FAIL\t3\t" + tempFail},
			{"no entry", "bob", "secret", "FAIL\t4\t" + tempFail},
		} {
			if r := outageAuth(t, conn, sc, i+2, "PLAIN", outagePlain(tc.user, tc.pw)); !strings.HasPrefix(r, tc.want) {
				t.Errorf("%s: %q, want %q", tc.name, r, tc.want)
			}
		}
	})
}

// Only an unreachable backend opens the window: a failure the passdb itself
// reported (a disabled account an identity provider calls an error, a broken
// query) is a temporary failure even with a good entry, and so is any outage
// with the window off.
func TestOutageNeedsAnUnreachableBackendAndAWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		outage time.Duration
	}{
		{"backend answered with an error", errors.New("HTTP 401"), time.Hour},
		{"window off", errCutOff, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
				db := &downPassdb{}
				cache := mk(time.Millisecond, 0)
				cache.SetOutageTTL(tc.outage)
				conn, sc := outageServer(t, db, cache)
				if r := outageAuth(t, conn, sc, 1, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t1") {
					t.Fatalf("seeding login: %q", r)
				}
				time.Sleep(5 * time.Millisecond)
				db.down(tc.err)
				if r := outageAuth(t, conn, sc, 2, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "FAIL\t2\t"+tempFail) {
					t.Errorf("%q, want a temporary failure", r)
				}
			})
		})
	}
}

// A refused password is never served in an outage: the negative entry
// lapses at its own lifetime and the login gets a temporary failure.
func TestOutageNeverAnswersANegativeEntry(t *testing.T) {
	eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
		db := &downPassdb{}
		cache := mk(time.Millisecond, time.Millisecond)
		cache.SetOutageTTL(time.Hour)
		conn, sc := outageServer(t, db, cache)
		if r := outageAuth(t, conn, sc, 1, "PLAIN", outagePlain("alice", "guess")); !strings.HasPrefix(r, "FAIL\t1") || strings.Contains(r, tempFail) {
			t.Fatalf("seeding refusal: %q", r)
		}
		time.Sleep(5 * time.Millisecond)
		db.down(errCutOff)
		if r := outageAuth(t, conn, sc, 2, "PLAIN", outagePlain("alice", "guess")); !strings.HasPrefix(r, "FAIL\t2\t"+tempFail) {
			t.Errorf("%q, want a temporary failure", r)
		}
	})
}

// A cached bearer token answers an outage only until the token's own expiry.
func TestOutageNeverAnswersPastTheTokenExpiry(t *testing.T) {
	for _, tc := range []struct {
		name string
		exp  time.Duration
		want string
	}{
		{"token still valid", time.Hour, "OK\t2\tuser=alice"},
		{"token expired", 2 * time.Second, "FAIL\t2\t" + tempFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachDriver(t, func(t *testing.T, mk func(ttl, neg time.Duration) *Cache) {
				db := &downPassdb{exp: time.Now().Add(tc.exp).Unix()}
				cache := mk(time.Millisecond, 0)
				cache.SetOutageTTL(time.Hour)
				conn, sc := outageServer(t, downTokenPassdb{db}, cache)
				msg := b64(fmt.Sprintf(bearerMsg, "secret"))
				if r := outageAuth(t, conn, sc, 1, MechOAuthBearer, msg); !strings.HasPrefix(r, "OK\t1") {
					t.Fatalf("seeding login: %q", r)
				}
				db.down(errCutOff)
				// Past the entry's lifetime; for the expired case past the
				// token's exp too, which counts whole seconds.
				wait := 5 * time.Millisecond
				if tc.exp < time.Minute {
					wait = time.Until(time.Unix(db.exp, 0)) + 100*time.Millisecond
				}
				time.Sleep(wait)
				if r := outageAuth(t, conn, sc, 2, MechOAuthBearer, msg); !strings.HasPrefix(r, tc.want) {
					t.Errorf("%q, want %q", r, tc.want)
				}
			})
		})
	}
}

// An outage is two Info lines whatever the number of logins: one when the
// first login is answered from an expired entry, one when the passdb answers
// again. Each login answered in between is Debug, under the default handler's
// Info level not written.
func TestOutageLogsTwoInfoLines(t *testing.T) {
	passdbOutage.Store(false)
	holdFor(t, 50*time.Millisecond)
	buf, restore := captureSlog(t)
	defer restore()
	db := &downPassdb{}
	cache := NewCache(1<<20, time.Millisecond, 0)
	cache.SetOutageTTL(time.Hour)
	conn, sc := outageServer(t, db, cache)
	if r := outageAuth(t, conn, sc, 1, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t1") {
		t.Fatalf("seeding login: %q", r)
	}
	time.Sleep(5 * time.Millisecond)
	db.down(errCutOff)
	for id := 2; id <= 4; id++ {
		if r := outageAuth(t, conn, sc, id, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t") {
			t.Fatalf("login %d in the outage: %q", id, r)
		}
	}
	db.down(nil)
	// The next lookup past the hold is the probe, and the passdb answers it.
	time.Sleep(60 * time.Millisecond)
	if r := outageAuth(t, conn, sc, 5, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t5") {
		t.Fatalf("login after the outage: %q", r)
	}
	out := buf.String()
	if n := strings.Count(out, "passdb unreachable; answering logins"); n != 1 {
		t.Errorf("outage start logged %d times, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, "passdb answers again"); n != 1 {
		t.Errorf("outage end logged %d times, want 1:\n%s", n, out)
	}
	if strings.Contains(out, "login answered from an expired cache entry") {
		t.Errorf("a per-login line reached Info:\n%s", out)
	}
}

// penaltyRun serves db behind a penalty store and returns the connection, the
// store, and the penalty counts each login was delayed for, in order.
func penaltyRun(t *testing.T, db Passdb, cache *Cache) (net.Conn, *bufio.Scanner, *stubPenalty, func() []int) {
	t.Helper()
	p := newStubPenalty()
	var mu sync.Mutex
	var delayedFor []int
	srv := NewServer([]Passdb{db}, WithCache(cache), WithFailureDelay(0), WithInternalFailureDelay(0),
		WithPenalty(p, func(n int) int {
			mu.Lock()
			defer mu.Unlock()
			delayedFor = append(delayedFor, n)
			return 0
		}))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck
	time.Sleep(20 * time.Millisecond)
	conn, sc := dialAndHandshake(t, addr)
	t.Cleanup(func() { conn.Close() })
	return conn, sc, p, func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), delayedFor...)
	}
}

// N wrong passwords in an outage raise the penalty as N wrong passwords do
// with the passdb up, though each reply is temp_fail; the right password that
// follows is delayed for the same count in both, and resets it.
func TestOutageWrongPasswordsCountTowardThePenalty(t *testing.T) {
	const n = 3
	run := func(t *testing.T, outage bool) ([]int, map[string]int) {
		db := &downPassdb{}
		cache := NewCache(1<<20, time.Millisecond, 0)
		cache.SetOutageTTL(time.Hour)
		conn, sc, p, delayed := penaltyRun(t, db, cache)
		if r := outageAuth(t, conn, sc, 1, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t1") {
			t.Fatalf("seeding login: %q", r)
		}
		time.Sleep(5 * time.Millisecond)
		if outage {
			db.down(errCutOff)
		}
		for i := range n {
			r := outageAuth(t, conn, sc, i+2, "PLAIN", outagePlain("alice", "guess"))
			if outage && !strings.HasPrefix(r, fmt.Sprintf("FAIL\t%d\t%s", i+2, tempFail)) {
				t.Errorf("wrong password %d in the outage: %q, want temp_fail", i+1, r)
			}
			if !strings.HasPrefix(r, "FAIL\t") {
				t.Errorf("wrong password %d: %q", i+1, r)
			}
		}
		p.mu.Lock()
		before := map[string]int{}
		for k, v := range p.counters {
			before[k] = v
		}
		p.mu.Unlock()
		if r := outageAuth(t, conn, sc, n+2, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t") {
			t.Fatalf("right password after them: %q", r)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.counters) != 0 {
			t.Errorf("the right password left the penalty at %v", p.counters)
		}
		return delayed(), before
	}
	liveDelays, liveCount := run(t, false)
	downDelays, downCount := run(t, true)
	if liveCount["127.0.0.1"] != n {
		t.Fatalf("live: penalty %v after %d wrong passwords, want %d", liveCount, n, n)
	}
	if fmt.Sprint(downCount) != fmt.Sprint(liveCount) {
		t.Errorf("penalty after %d wrong passwords: outage %v, live %v", n, downCount, liveCount)
	}
	if fmt.Sprint(downDelays) != fmt.Sprint(liveDelays) {
		t.Errorf("delays: outage %v, live %v", downDelays, liveDelays)
	}
}

// Every login the outage could not serve waits the same: a wrong password
// takes as long as a user with no entry, so the delay tells nothing.
func TestOutageRefusalsTakeTheSameTime(t *testing.T) {
	const delay = 150 * time.Millisecond
	db := &downPassdb{}
	cache := NewCache(1<<20, time.Millisecond, 0)
	cache.SetOutageTTL(time.Hour)
	srv := NewServer([]Passdb{db}, WithCache(cache), WithFailureDelay(400*time.Millisecond), WithInternalFailureDelay(delay))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck
	time.Sleep(20 * time.Millisecond)
	conn, sc := dialAndHandshake(t, addr)
	t.Cleanup(func() { conn.Close() })
	if r := outageAuth(t, conn, sc, 1, "PLAIN", outagePlain("alice", "secret")); !strings.HasPrefix(r, "OK\t1") {
		t.Fatalf("seeding login: %q", r)
	}
	time.Sleep(5 * time.Millisecond)
	db.down(errCutOff)
	took := func(id int, user, pw string) time.Duration {
		start := time.Now()
		if r := outageAuth(t, conn, sc, id, "PLAIN", outagePlain(user, pw)); !strings.Contains(r, tempFail) {
			t.Fatalf("%s/%s: %q, want temp_fail", user, pw, r)
		}
		return time.Since(start)
	}
	mismatch := took(2, "alice", "guess")
	noEntry := took(3, "bob", "secret")
	for name, d := range map[string]time.Duration{"mismatch": mismatch, "no entry": noEntry} {
		if d < delay || d > delay+100*time.Millisecond {
			t.Errorf("%s took %v, want the internal failure delay %v", name, d, delay)
		}
	}
}

// holdFor sets the hold through its setting for one test.
func holdFor(t *testing.T, d time.Duration) {
	t.Helper()
	old := holdDuration()
	SetUnreachableHold(d)
	t.Cleanup(func() { SetUnreachableHold(old) })
}
