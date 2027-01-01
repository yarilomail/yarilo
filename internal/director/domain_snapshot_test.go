package director

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/cluster/ring"
)

// domainNode is a ring member under the domain policy that knows two backends;
// no periodic exchange helps it.
func domainNode(t *testing.T, seeds ...string) (*Server, string) {
	t.Helper()
	s, addr := startRingNodeWith(t, "domain-join", seeds, 3, -1, func(o *Options) {
		o.AssignmentPolicy, o.DomainExpire, o.UserExpire = policyDomain, time.Hour, time.Hour
	})
	for _, ip := range []string{"10.0.0.1", "10.0.0.2"} {
		s.ring.AddBackend(&ring.Backend{IP: ip, Port: 10143, Up: true, Vhosts: 100})
	}
	return s, addr
}

// A director that joins leaves the domains in use where they are: logins
// through it in another order than the first ones move and split none (#3138).
func TestAJoiningDirectorLearnsTheDomainPlacements(t *testing.T) {
	a, addrA := domainNode(t)
	b, _ := domainNode(t, addrA)
	waitRingLinked(t, a, b)
	domains := []string{"one.test", "two.test"}
	for _, d := range domains {
		ringLookup(a, "1", "u1@"+d)
	}
	waitFor(t, 10*time.Second, func() bool { return len(b.domainDir.List()) == len(domains) })
	before := map[string]string{}
	for _, d := range domains {
		before[d] = placedOn([]*Server{a}, d)[0]
	}
	if before["one.test"] == before["two.test"] {
		t.Fatalf("both domains on one backend: %v; the row needs two", before)
	}

	c, _ := domainNode(t, addrA)
	nodes := []*Server{a, b, c}
	waitRingLinked(t, nodes...)
	waitFor(t, 10*time.Second, func() bool { return len(c.domainDir.List()) == len(domains) })
	slices.Reverse(domains)
	for _, d := range domains {
		ringLookup(c, "2", "u2@"+d)
	}
	for _, d := range domains {
		if got := placedOn(nodes, d); got[2] != before[d] || got[0] != before[d] {
			t.Errorf("%s was on %s, after a login through the joiner the directors hold %v", d, before[d], got)
		}
	}
}

// expectDomain reads rd up to the placement of domain, past everything else.
func expectDomain(t *testing.T, rd *bufio.Reader, domain string) {
	t.Helper()
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("no placement of %s before the end: %v", domain, err)
		}
		if strings.HasPrefix(line, "DOMAIN\t"+domain+"\t10.0.0.1:10143\t") {
			return
		}
	}
}

const peerPlacement = "DOMAIN\tpeer.test\t10.0.0.2:10143\t7\t127.0.0.1:1\t60000\n"

func waitPeerPlacement(t *testing.T, s *Server) {
	t.Helper()
	waitFor(t, 10*time.Second, func() bool {
		e := s.domainDir.Get("peer.test")
		return e != nil && e.Host == "10.0.0.2:10143"
	})
}

// The answer to a JOIN alone carries the placements: the joiner has them
// before any ring link is up, so before the first login it serves (#3138).
func TestTheJoinAnswerCarriesTheDomainPlacements(t *testing.T) {
	a, addrA := domainNode(t)
	a.domainDir.Set("one.test", "10.0.0.1:10143")
	// The joiner's port greets the seed's dial-back and closes, and it runs no
	// membership: it has no ring link.
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() //nolint:errcheck
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			io.WriteString(c, "DONE\n") //nolint:errcheck
			c.Close()                   //nolint:errcheck
		}
	}()
	joiner := NewWithOptions(testOptions(Options{RingSecret: []byte("domain-join"), AssignmentPolicy: policyDomain,
		DomainExpire: time.Hour, LocalIP: "127.0.0.1", LocalPort: ln.Addr().(*net.TCPAddr).Port}))
	if err := joiner.membership.joinVia(t.Context(), addrA); err != nil {
		t.Fatal(err)
	}
	if e := joiner.domainDir.Get("one.test"); e == nil || e.Host != "10.0.0.1:10143" {
		t.Errorf("after the JOIN the joiner holds %v, want one.test on 10.0.0.1", e)
	}
}

// On a ring link each end sends its placements and takes the other's. The far
// end is the row's, so no other path can bring them.
func TestEachEndOfARingLinkExchangesTheDomainPlacements(t *testing.T) {
	t.Run("the end that accepts", func(t *testing.T) {
		s, addr := domainNode(t)
		s.domainDir.Set("one.test", "10.0.0.1:10143")
		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()                                     //nolint:errcheck
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) // ends a hung row
		rd := bufio.NewReader(conn)
		nonce := ""
		for line := ""; line != "DONE\n"; {
			if line, err = rd.ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if v, ok := strings.CutPrefix(line, "RING-NONCE\t"); ok {
				nonce = strings.TrimSpace(v)
			}
		}
		self := Member{IP: "127.0.0.1", Port: 1}
		proof := hex.EncodeToString(peerProof([]byte("domain-join"), nonce, self))
		if _, err := fmt.Fprintf(conn, "ME\t%s\t%d\t1\nPEER\t1\t%s\nDONE\n%s", self.IP, self.Port, proof, peerPlacement); err != nil {
			t.Fatal(err)
		}
		expectDomain(t, rd, "one.test")
		waitPeerPlacement(t, s)
	})
	t.Run("the end that dials", func(t *testing.T) {
		s, _ := domainNode(t)
		s.domainDir.Set("one.test", "10.0.0.1:10143")
		ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close() //nolint:errcheck
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { _, _ = s.membership.connectRight(ctx, ln.Addr().String()); close(done) }()
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) // ends a hung row
		if _, err := io.WriteString(conn, "RING-NONCE\tn\nDONE\n"+peerPlacement); err != nil {
			t.Fatal(err)
		}
		expectDomain(t, bufio.NewReader(conn), "one.test")
		waitPeerPlacement(t, s)
		cancel()
		conn.Close() //nolint:errcheck
		<-done
	})
}

// A snapshot line carries what is left of a placement's life, and a line for
// the placement already held does not renew it.
func TestADomainSnapshotKeepsTheLifeOfAPlacement(t *testing.T) {
	d := NewDomainDir(time.Hour, "10.1.1.1:9090")
	left := func(name string) time.Duration {
		e := d.Get(name)
		if e == nil {
			return 0
		}
		return time.Until(e.ExpiresAt).Round(time.Minute)
	}
	const hostA, hostB, peer = "10.0.0.1:10143", "10.0.0.2:10143", "10.2.2.2:9090"
	for _, r := range []struct {
		name, domain, host string
		seq                uint64
		left               time.Duration
		moved, wantHost    string
		wantLeft           time.Duration
	}{
		{"new", "one.test", hostA, 5, 20 * time.Minute, "", hostA, 20 * time.Minute},
		{"the same again does not renew", "one.test", hostA, 5, 50 * time.Minute, "", hostA, 20 * time.Minute},
		{"older is not taken", "one.test", hostB, 4, 50 * time.Minute, "", hostA, 20 * time.Minute},
		{"newer moves it", "one.test", hostB, 6, 30 * time.Minute, hostA, hostB, 30 * time.Minute},
		{"no life left", "two.test", hostA, 7, 0, "", "", 0},
		{"at most one expiry", "three.test", hostA, 8, 5 * time.Hour, "", hostA, time.Hour},
	} {
		if moved := d.MergeSnapshot(r.domain, r.host, r.seq, peer, r.left); moved != r.moved {
			t.Errorf("%s: moved from %q, want %q", r.name, moved, r.moved)
		}
		host := ""
		if e := d.Get(r.domain); e != nil {
			host = e.Host
		}
		if host != r.wantHost || left(r.domain) != r.wantLeft {
			t.Errorf("%s: on %q for %v, want %q for %v", r.name, host, left(r.domain), r.wantHost, r.wantLeft)
		}
	}
	// The peers may have heard a placement almost one expiry ago.
	if _, _, _, respread := d.Claim("one.test", hostB); !respread {
		t.Error("the first use after a snapshot does not spread the placement")
	}
	if _, seq, _, _ := d.Claim("four.test", hostA); seq <= 8 {
		t.Errorf("a placement made after the snapshot has seq %d, want it above every seq seen", seq)
	}
}

// What is not a placement, or is one on a backend that left, is not taken.
func TestADomainLineThatIsNotTaken(t *testing.T) {
	s, _ := domainNode(t)
	s.removeBackend("10.0.0.2", 1, nil)
	for _, line := range []string{
		"DOMAIN\tone.test\t10.0.0.1:10143\tx\tp\t1000",
		"DOMAIN\tone.test\t10.0.0.1:10143\t5\tp\tx",
		"DOMAIN\tone.test\t10.0.0.1:10143\t5\tp",
		"DOMAIN\tone.test\t10.0.0.2:10143\t5\tp\t60000",
	} {
		s.membership.applyDomainLine(strings.Split(line, "\t"))
		if got := s.domainDir.List(); len(got) != 0 {
			t.Errorf("%q was taken: %+v", line, got)
		}
	}
	cli, srv := net.Pipe()
	defer cli.Close() //nolint:errcheck
	s.domainDir.Set("a\tb.test", "10.0.0.1:10143")
	go func() { s.membership.sendDomainSnapshot(srv); srv.Close() }() //nolint:errcheck
	raw, err := io.ReadAll(cli)
	if err != nil {
		t.Fatal(err)
	}
	line := string(raw)
	s.domainDir.Delete("a\tb.test")
	s.membership.applyDomainLine(strings.Split(strings.TrimRight(line, "\n"), "\t"))
	if got := s.domainDir.List(); len(got) != 1 || got[0].Domain != "a\tb.test" {
		t.Errorf("a name with a TAB came back as %+v from %q", got, line)
	}
}
