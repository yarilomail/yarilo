package director

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/cluster/ring"
)

// ringExpire is the domain and user expiry of the three-director rings below.
// Two seconds: the session refresh ticks at least a second apart, so its
// half-expiry step needs an expiry of two seconds or more.
const ringExpire = 2 * time.Second

// startDomainRing runs three directors in one ring under domain policy with
// short expiries and the session refresh running, each knowing two backends.
func startDomainRing(t *testing.T) []*Server {
	t.Helper()
	var nodes []*Server
	var seeds []string
	for i := 0; i < 3; i++ {
		srv := NewWithOptions(testOptions(Options{
			PingInterval:        24 * time.Hour,
			RingSecret:          []byte("domain-ring"),
			MinMembers:          3,
			AntiEntropyInterval: -1, // the placements must travel by their own events
			SeedPollInterval:    -1,
			AssignmentPolicy:    policyDomain,
			UserExpire:          ringExpire,
			DomainExpire:        ringExpire,
		}))
		ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		host, portStr, _ := net.SplitHostPort(ln.Addr().String())
		port, _ := strconv.Atoi(portStr)
		srv.opts.LocalIP, srv.opts.LocalPort = host, port
		srv.membership.self = Member{IP: host, Port: port}
		srv.domainDir.self = srv.membership.self.String()
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); ln.Close() })
		srv.StartMembership(ctx, seeds) // before the accepts, as main starts it
		go func() { _ = srv.listenOn(ctx, ln) }()
		srv.StartSessionRefresh(ctx)
		for _, ip := range []string{"10.0.0.1", "10.0.0.2"} {
			srv.ring.AddBackend(&ring.Backend{IP: ip, Port: 10143, Up: true, Vhosts: 100})
		}
		nodes = append(nodes, srv)
		seeds = append(seeds, ln.Addr().String())
	}
	waitFor(t, 5*time.Second, func() bool {
		for _, n := range nodes {
			if len(n.membership.Members()) != 3 {
				return false
			}
		}
		return true
	})
	// A placement sent before the links are up is lost: the exchange on connect
	// carries no domains, and anti-entropy is off here.
	waitRingLinked(t, nodes...)
	return nodes
}

func ringLookup(s *Server, id, user string) {
	s.handleLookup(&client{conn: nopConn{}}, []string{"LOOKUP", id, user, ""})
}

// placedOn is where each director holds the domain, "" for nowhere.
func placedOn(nodes []*Server, domain string) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		if e := n.domainDir.Get(domain); e != nil {
			out[i] = e.Host
		}
	}
	return out
}

func onePlacement(got []string) bool {
	return got[0] != "" && got[0] == got[1] && got[1] == got[2]
}

// waitAllGone waits one expiry, and a little for scheduling, for every
// director to drop the domain.
func waitAllGone(t *testing.T, nodes []*Server, domain string) {
	t.Helper()
	deadline := time.Now().Add(ringExpire + 200*time.Millisecond)
	for time.Now().Before(deadline) {
		got := placedOn(nodes, domain)
		if got[0] == "" && got[1] == "" && got[2] == "" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("one expiry after the last use the domain is still placed: %v", placedOn(nodes, domain))
}

// A session that lives past the expiry keeps its domain's placement on every
// director, not only the one it opened on; once it closes, all of them drop it
// within one expiry (#2822).
func TestALongSessionKeepsItsDomainOnEveryDirector(t *testing.T) {
	nodes := startDomainRing(t)
	ringLookup(nodes[0], "1", "u1@one.test")
	nodes[0].handleSessionOpen(&client{conn: nopConn{}}, []string{"SESSION-OPEN", "s1", "u1@one.test", "10.0.0.1", "imap"})
	waitFor(t, 2*time.Second, func() bool { return onePlacement(placedOn(nodes, "one.test")) })

	time.Sleep(3 * ringExpire)
	if got := placedOn(nodes, "one.test"); !onePlacement(got) {
		t.Fatalf("after three expiries with the session open the directors hold %v, want one placement on all", got)
	}

	nodes[0].handleSessionClose(&client{conn: nopConn{}}, []string{"SESSION-CLOSE", "s1"})
	waitAllGone(t, nodes, "one.test")
}

// A domain used only by lookups with no session, as LMTP deliveries are, has
// one placement on every director, and a lookup through another director lands
// on it; after the last lookup all drop it within one expiry (#2822).
func TestADomainUsedWithoutSessionsKeepsOnePlacement(t *testing.T) {
	nodes := startDomainRing(t)
	stop := time.Now().Add(3 * ringExpire)
	for i := 0; time.Now().Before(stop); i++ {
		ringLookup(nodes[0], strconv.Itoa(i), "u1@one.test")
		time.Sleep(ringExpire / 10)
	}
	got := placedOn(nodes, "one.test")
	if !onePlacement(got) {
		t.Fatalf("after three expiries of lookups through one director the directors hold %v, want one placement on all", got)
	}

	// Another user of the domain, first seen by another director.
	ringLookup(nodes[2], "x", "u2@one.test")
	if e := nodes[2].userDir.Get("u2@one.test"); e == nil || e.Host != got[0] {
		t.Fatalf("a lookup through another director put u2 on %v, the domain sits on %s", e, got[0])
	}

	waitAllGone(t, nodes, "one.test")
}

// A placement spread again (same seq, same director) extends the peer's entry
// and is not taken for a move; an expired entry neither blocks a newer
// placement nor counts as the one it moved from.
func TestAMergeRenewsAndAnExpiredEntryDoesNotBlock(t *testing.T) {
	d := NewDomainDir(100*time.Millisecond, "10.1.1.1:9090")
	if from := d.Merge("one.test", "10.0.0.1:10143", 5, "10.2.2.2:9090", "peer"); from != "" {
		t.Fatalf("a first placement reported a move from %q", from)
	}
	time.Sleep(70 * time.Millisecond)
	if from := d.Merge("one.test", "10.0.0.1:10143", 5, "10.2.2.2:9090", "peer"); from != "" {
		t.Fatalf("the same placement again reported a move from %q", from)
	}
	time.Sleep(70 * time.Millisecond)
	if e := d.Get("one.test"); e == nil {
		t.Fatal("the placement spread again did not extend the entry")
	}

	// An entry that expired with a higher seq does not hold off a newer
	// placement elsewhere, nor make it a move.
	d.Merge("two.test", "10.0.0.1:10143", 50, "10.2.2.2:9090", "peer")
	time.Sleep(120 * time.Millisecond)
	if from := d.Merge("two.test", "10.0.0.2:10143", 9, "10.3.3.3:9090", "peer"); from != "" {
		t.Errorf("a placement after expiry reported a move from %q", from)
	}
	if e := d.Get("two.test"); e == nil || e.Host != "10.0.0.2:10143" {
		t.Errorf("the expired entry blocked the newer placement: %v", e)
	}
	// one.test has expired by now; List shows only live placements.
	if got := d.List(); len(got) != 1 || got[0].Domain != "two.test" {
		t.Errorf("List = %+v, want two.test alone", got)
	}
}

// Logins of pinned users racing a move of their domain never put the domain
// back where it was: after each move every director holds it on the target.
func TestPinnedLoginsDoNotUndoAMove(t *testing.T) {
	nodes := startDomainRing(t)
	users := []string{"u1@one.test", "u2@one.test", "u3@one.test", "u4@one.test"}
	for i, u := range users {
		ringLookup(nodes[0], strconv.Itoa(i), u)
	}
	waitFor(t, 2*time.Second, func() bool { return onePlacement(placedOn(nodes, "one.test")) })

	hosts := []string{"10.0.0.1:10143", "10.0.0.2:10143"}
	for round := 0; round < 30; round++ {
		from := placedOn(nodes, "one.test")[0]
		to := hosts[0]
		if from == to {
			to = hosts[1]
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					ringLookup(nodes[0], "r", users[(w+i)%len(users)])
				}
			}(w)
		}
		time.Sleep(2 * time.Millisecond)
		nodes[0].moveDomain("one.test", from, to)
		time.Sleep(5 * time.Millisecond)
		close(stop)
		wg.Wait()
		waitFor(t, 2*time.Second, func() bool {
			got := placedOn(nodes, "one.test")
			return onePlacement(got) && got[0] == to
		})
	}
}
