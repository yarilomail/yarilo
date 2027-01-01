package director

import (
	"bufio"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// peerConns counts the ring connections s holds from or to peer.
func peerConns(s *Server, peer Member) int {
	m := s.membership
	m.rightMu.Lock()
	defer m.rightMu.Unlock()
	n := 0
	for _, meta := range m.ringConns {
		if meta.peer.equal(peer) {
			n++
		}
	}
	return n
}

// A dial to a member that is not the dialer's right neighbour is sent on with
// CONNECT to the one that is; with one attempt allowed, the redirect is not
// that attempt, and no member is declared dead (#754, #3125).
func TestAStaleDialTargetFollowsTheConnectRedirect(t *testing.T) {
	srvA, addrA := startRingNodeWith(t, "shared-secret", nil, 3, -1, func(o *Options) { o.Limits.PeerDialAttempts = 1 })
	srvB, _ := startRingNode(t, "shared-secret", []string{addrA}, 3)
	srvC, _ := startRingNode(t, "shared-secret", []string{addrA}, 3)
	srvs := []*Server{srvA, srvB, srvC}
	waitFor(t, 5*time.Second, func() bool {
		for _, s := range srvs {
			if len(s.membership.Members()) != 3 {
				return false
			}
		}
		return true
	})
	waitRingLinked(t, srvA, srvB, srvC)

	x := srvA.membership
	right, ok := x.rightNeighbor()
	if !ok {
		t.Fatal("no right neighbour in a ring of three")
	}
	var stale Member
	var rightSrv *Server
	for _, s := range srvs {
		switch self := s.membership.self; {
		case self.equal(right):
			rightSrv = s
		case !self.equal(x.self):
			stale = self
		}
	}
	before := peerConns(rightSrv, x.self)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { x.dialRight(ctx, stale); close(done) }()
	waitFor(t, 5*time.Second, func() bool { return peerConns(rightSrv, x.self) > before })
	// As a retarget does: cancel, and close the connection this dial holds.
	cancel()
	x.rightMu.Lock()
	if x.dialConn != nil {
		_ = x.dialConn.Close()
	}
	x.rightMu.Unlock()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the dial did not end on its cancel")
	}
	for _, want := range []Member{stale, right} {
		still := false
		for _, mem := range x.Members() {
			if mem.equal(want) {
				still = true
			}
		}
		if !still {
			t.Errorf("%v was declared dead after the redirect", want)
		}
	}
}

// A redirected dialer that is still writing its handshake and snapshots writes
// them all: the director closes after the dialer, so the CONNECT is never lost
// to a failed write.
func TestARedirectedDialerFinishesItsWrites(t *testing.T) {
	srvA, addrA := startRingNode(t, "shared-secret", nil, 3)
	srvB, addrB := startRingNode(t, "shared-secret", []string{addrA}, 3)
	srvC, _ := startRingNode(t, "shared-secret", []string{addrA}, 3)
	srvs := []*Server{srvA, srvB, srvC}
	waitFor(t, 5*time.Second, func() bool {
		for _, s := range srvs {
			if len(s.membership.Members()) != 3 {
				return false
			}
		}
		return true
	})
	waitRingLinked(t, srvA, srvB, srvC)
	// The member whose right neighbour is not srvB dials srvB.
	m := srvA.membership
	if right, ok := m.rightNeighbor(); !ok || right.equal(srvB.membership.self) {
		m = srvC.membership
	}

	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", addrB)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()                                     //nolint:errcheck
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) // ends a hung row, asserts nothing
	rd := bufio.NewReader(conn)
	nonce := ""
	for line := ""; line != "DONE"; {
		if line, err = rd.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		line = strings.TrimRight(line, "\n")
		if v, ok := strings.CutPrefix(line, "RING-NONCE\t"); ok {
			nonce = v
		}
	}
	fmt.Fprintf(conn, "ME\t%s\t%d\t%d\nPEER\t1\t%s\n", m.self.IP, m.self.Port, time.Now().Unix(), //nolint:errcheck
		hex.EncodeToString(peerProof(m.secret, nonce, m.self)))
	line, err := rd.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "CONNECT\t") {
		t.Fatalf("answer to PEER %q, %v; want CONNECT", line, err)
	}
	// The rest of the handshake and a snapshot larger than the socket buffers.
	rest := "DONE\n" + strings.Repeat("USER\tu@d.test\t10.0.0.1\n", 1<<18)
	if _, err := io.WriteString(conn, rest); err != nil {
		t.Fatalf("the dialer's write after the redirect: %v", err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(rd); err != nil || len(b) != 0 {
		t.Errorf("after the dialer closed: %q, %v; want the end of the stream", b, err)
	}
}
