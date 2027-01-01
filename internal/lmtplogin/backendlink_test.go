package lmtplogin

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

func redials(t *testing.T) float64 {
	t.Helper()
	var m dto.Metric
	if err := backendLinksRedialled.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// The backend connection lives for the inbound session: a second message
// goes on it after RSET, with no new dial (#2724).
func TestTheBackendConnectionLivesForTheSession(t *testing.T) {
	authAddr := startTestAuth(t)
	stub, backendAddr := newStubBackend(t)
	proxyAddr := startLMTPLogin(t, testOpts(Options{Hostname: "test.local", BackendAddr: backendAddr, AuthMasterAddr: authAddr}))

	mta := dialMTA(t, proxyAddr)
	mta.lmtpHandshake(t)
	for i, to := range []string{"alice@example.com", "bob@example.com", "carol@example.com"} {
		mta.mailFrom(t, "sender@example.com")
		mta.rcpt(t, to)
		mta.data(t, fmt.Sprintf("Subject: %d\r\n\r\nBody", i))
		if c := mta.readDataStatuses(t, 1); c[0] != 250 {
			t.Fatalf("message %d: %d", i, c[0])
		}
	}
	mta.quit(t)

	stub.mu.Lock()
	defer stub.mu.Unlock()
	if len(stub.deliveries) != 3 {
		t.Fatalf("stub got %d deliveries, want 3", len(stub.deliveries))
	}
	if stub.conns != 1 {
		t.Errorf("three messages on one session took %d backend connections, want 1", stub.conns)
	}
}

// flakyBackend answers one transaction per connection, then drops the
// connection: at the next RSET (dropAfterData) or right after the first RCPT
// (dropInRcpt). It counts connections and the recipients it delivered.
type flakyBackend struct {
	mu        sync.Mutex
	conns     int
	delivered []string
}

func startFlakyBackend(t *testing.T, dropInRcpt bool) (*flakyBackend, string) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	fb := &flakyBackend{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fb.mu.Lock()
			fb.conns++
			fb.mu.Unlock()
			go fb.serve(c, dropInRcpt)
		}
	}()
	return fb, ln.Addr().String()
}

func (fb *flakyBackend) serve(c net.Conn, dropInRcpt bool) {
	defer c.Close()
	rd := bufio.NewReader(c)
	rd.ReadString('\n') //nolint:errcheck // preamble
	fmt.Fprint(c, "220 flaky\r\n")
	var rcpts []string
	done := false
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimSpace(line)
		switch strings.ToUpper(strings.Fields(line + " x")[0]) {
		case "LHLO":
			fmt.Fprint(c, "250 flaky\r\n")
		case "RSET":
			if done {
				return // closed between two messages
			}
			fmt.Fprint(c, "250 OK\r\n")
		case "MAIL":
			fmt.Fprint(c, "250 OK\r\n")
		case "RCPT":
			if dropInRcpt && len(rcpts) == 1 {
				return // lost inside the transaction
			}
			path, _, _ := strings.Cut(line[8:], ">")
			rcpts = append(rcpts, strings.Trim(path, ":<"))
			fmt.Fprint(c, "250 OK\r\n")
		case "DATA":
			fmt.Fprint(c, "354 go\r\n")
			for {
				l, err := rd.ReadString('\n')
				if err != nil || l == ".\r\n" {
					break
				}
			}
			fb.mu.Lock()
			fb.delivered = append(fb.delivered, rcpts...)
			fb.mu.Unlock()
			for range rcpts {
				fmt.Fprint(c, "250 OK\r\n")
			}
			rcpts, done = nil, true
		default:
			fmt.Fprint(c, "250 OK\r\n")
		}
	}
}

// A connection found closed between two messages is dialled again, once, and
// the second message is delivered.
func TestABackendConnectionClosedBetweenMessagesIsDialledAgain(t *testing.T) {
	authAddr := startTestAuth(t)
	fb, backendAddr := startFlakyBackend(t, false)
	proxyAddr := startLMTPLogin(t, testOpts(Options{Hostname: "test.local", BackendAddr: backendAddr, AuthMasterAddr: authAddr}))

	before := redials(t)
	mta := dialMTA(t, proxyAddr)
	mta.lmtpHandshake(t)
	for i, to := range []string{"alice@example.com", "bob@example.com"} {
		mta.mailFrom(t, "sender@example.com")
		mta.rcpt(t, to)
		mta.data(t, "Subject: x\r\n\r\nBody")
		if c := mta.readDataStatuses(t, 1); c[0] != 250 {
			t.Fatalf("message %d: %d, want 250", i, c[0])
		}
	}
	mta.quit(t)
	if d := redials(t) - before; d != 1 {
		t.Errorf("redials %v, want 1", d)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.conns != 2 || len(fb.delivered) != 2 {
		t.Errorf("connections %d, delivered %v; want 2 and both", fb.conns, fb.delivered)
	}
}

// A connection lost inside a transaction is a 451 for every recipient it
// carried, the one it had accepted included; nothing is redialled for it.
func TestABackendConnectionLostInsideATransactionIs451(t *testing.T) {
	authAddr := startTestAuth(t)
	fb, backendAddr := startFlakyBackend(t, true)
	proxyAddr := startLMTPLogin(t, testOpts(Options{Hostname: "test.local", BackendAddr: backendAddr, AuthMasterAddr: authAddr}))

	mta := dialMTA(t, proxyAddr)
	mta.lmtpHandshake(t)
	mta.mailFrom(t, "sender@example.com")
	mta.rcpt(t, "alice@example.com")
	mta.rcpt(t, "bob@example.com")
	mta.data(t, "Subject: x\r\n\r\nBody")
	for i, c := range mta.readDataStatuses(t, 2) {
		if c != 451 {
			t.Errorf("recipient %d: %d, want 451", i, c)
		}
	}
	mta.quit(t)
	// A redial would come before the 451s; a probe greeted after it means the
	// backend has counted every connection before the probe.
	greetedProbe(t, backendAddr)
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if fb.conns != 2 || len(fb.delivered) != 0 {
		t.Errorf("connections %d besides the probe, delivered %v; want 1 and none", fb.conns-1, fb.delivered)
	}
}

// greetedProbe dials the flaky backend and waits for its greeting: it
// accepts one at a time, so every earlier connection is counted.
func greetedProbe(t *testing.T, addr string) {
	t.Helper()
	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := fmt.Fprint(c, "PROBE\r\n"); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || !strings.HasPrefix(line, "220") {
		t.Fatalf("probe greeting %q, %v", line, err)
	}
}
