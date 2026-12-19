package login

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

// scramChain is a passdb that can serve SCRAM, so the real service announces
// it; the logins themselves are not under test here.
type scramChain struct{}

func (scramChain) Authenticate(*protocol.Request) (protocol.Result, error) {
	return protocol.ResultNext, nil
}
func (scramChain) LookupSCRAMSha256(string) (*sasl.ScramCredentials, error) {
	return nil, nil
}
func (scramChain) LookupSCRAMSha1(string) (*sasl.ScramCredentials, error) { return nil, nil }

// realService runs yarilo-auth's protocol server with auth.mechanisms set to
// mechs (nil: unset), and answers a dialer to it.
func realService(t *testing.T, mechs []string) relayDialer {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := protocol.NewServer([]protocol.Passdb{scramChain{}}, protocol.WithMechanisms(mechs))
	go srv.Serve(ctx, ln) //nolint:errcheck
	time.Sleep(30 * time.Millisecond)
	return relayTo(t, addr)
}

// session runs one protocol's pre-auth loop over a pipe and hands back the
// client end.
func session(t *testing.T, p Protocol, rc relayContext) (net.Conn, *bufio.Reader) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() }) //nolint:errcheck
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		_, _, _, _ = extractPreamble(server, bufio.NewReader(server), p, nil, testOpts(Options{Protocol: p}), rc)
	}()
	return client, bufio.NewReader(client)
}

func readLineT(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	l, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return strings.TrimRight(l, "\r\n")
}

// readUntilJoined reads lines up to the first one starting with stop, joined.
func readUntilJoined(t *testing.T, r *bufio.Reader, stop string) string {
	t.Helper()
	var out []string
	for {
		l := readLineT(t, r)
		out = append(out, l)
		if strings.HasPrefix(l, stop) {
			return strings.Join(out, "\n")
		}
	}
}

// What each login proxy offers is what auth.mechanisms lists, the same in
// IMAP, POP3, submission and ManageSieve; a mechanism outside it is refused as
// unsupported; and with the key unset the lists are those of develop before
// it (#2830).
func TestTheProxiesOfferAuthMechanisms(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		mechs                   []string
		imap, pop3, smtp, sieve string // the advertised list
		refuse                  string // a mechanism outside the list
	}{
		// As develop answered before the key existed.
		{"unset", nil,
			"AUTH=PLAIN AUTH=LOGIN AUTH=SCRAM-SHA-1 AUTH=SCRAM-SHA-256", "SASL PLAIN LOGIN SCRAM-SHA-1 SCRAM-SHA-256",
			"250-AUTH PLAIN LOGIN SCRAM-SHA-1 SCRAM-SHA-256", `"SASL" "PLAIN LOGIN SCRAM-SHA-1 SCRAM-SHA-256"`, ""},
		{"SCRAM only", []string{"SCRAM-SHA-256"},
			"AUTH=SCRAM-SHA-256", "SASL SCRAM-SHA-256",
			"250-AUTH SCRAM-SHA-256", `"SASL" "SCRAM-SHA-256"`, "PLAIN"},
		{"no SCRAM-SHA-1, no LOGIN", []string{"PLAIN", "SCRAM-SHA-256"},
			"AUTH=PLAIN AUTH=SCRAM-SHA-256", "SASL PLAIN SCRAM-SHA-256",
			"250-AUTH PLAIN SCRAM-SHA-256", `"SASL" "PLAIN SCRAM-SHA-256"`, "LOGIN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := relayContext{dial: realService(t, tc.mechs), sessionID: "s1"}

			// IMAP: the greeting's capabilities.
			c, r := session(t, ProtocolIMAP, rc)
			greet := readLineT(t, r)
			if got := authOf(greet, "AUTH="); got != tc.imap {
				t.Errorf("IMAP offers %q, want %q (%s)", got, tc.imap, greet)
			}
			if tc.refuse != "" {
				c.Write([]byte("a1 AUTHENTICATE " + tc.refuse + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.Contains(l, "a1 NO Unsupported mechanism") {
					t.Errorf("IMAP AUTHENTICATE %s: %q", tc.refuse, l)
				}
				if tc.refuse == "PLAIN" {
					if !strings.Contains(greet, "LOGINDISABLED") {
						t.Errorf("IMAP without PLAIN does not say LOGINDISABLED: %q", greet)
					}
					c.Write([]byte("a2 LOGIN u p\r\n")) //nolint:errcheck
					if l := readLineT(t, r); !strings.Contains(l, "a2 NO [CANNOT]") {
						t.Errorf("IMAP LOGIN without PLAIN: %q", l)
					}
				}
			}

			// POP3: CAPA's SASL line, and USER with PLAIN.
			c, r = session(t, ProtocolPOP3, rc)
			readLineT(t, r)
			c.Write([]byte("CAPA\r\n")) //nolint:errcheck
			capa := readUntilJoined(t, r, ".")
			if got := lineWith(capa, "SASL"); got != tc.pop3 {
				t.Errorf("POP3 offers %q, want %q", got, tc.pop3)
			}
			if tc.refuse != "" {
				c.Write([]byte("AUTH " + tc.refuse + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.HasPrefix(l, "-ERR Unknown authentication mechanism") {
					t.Errorf("POP3 AUTH %s: %q", tc.refuse, l)
				}
				if tc.refuse == "PLAIN" {
					if strings.Contains(capa, "\nUSER") {
						t.Errorf("POP3 without PLAIN offers USER:\n%s", capa)
					}
					c.Write([]byte("USER u\r\n")) //nolint:errcheck
					if l := readLineT(t, r); !strings.HasPrefix(l, "-ERR") {
						t.Errorf("POP3 USER without PLAIN: %q", l)
					}
				}
			}

			// Submission: the EHLO AUTH line.
			c, r = session(t, ProtocolSubmission, rc)
			readLineT(t, r)
			c.Write([]byte("EHLO client.example\r\n")) //nolint:errcheck
			ehlo := readUntilJoined(t, r, "250 ")
			if got := lineWith(ehlo, "250-AUTH"); got != tc.smtp {
				t.Errorf("submission offers %q, want %q", got, tc.smtp)
			}
			if tc.refuse != "" {
				c.Write([]byte("AUTH " + tc.refuse + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.HasPrefix(l, "504 5.7.4") {
					t.Errorf("submission AUTH %s: %q", tc.refuse, l)
				}
			}

			// ManageSieve: the greeting's SASL line.
			c, r = session(t, ProtocolManageSieve, rc)
			greeting := readUntilJoined(t, r, "OK")
			if got := lineWith(greeting, `"SASL"`); got != tc.sieve {
				t.Errorf("ManageSieve offers %q, want %q", got, tc.sieve)
			}
			if tc.refuse != "" {
				c.Write([]byte(`AUTHENTICATE "` + tc.refuse + `"` + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.Contains(l, "Unsupported mechanism") {
					t.Errorf("ManageSieve AUTHENTICATE %s: %q", tc.refuse, l)
				}
			}
		})
	}
}

// authOf is the space-joined words of s starting with prefix.
func authOf(s, prefix string) string {
	var out []string
	for _, w := range strings.Fields(s) {
		if strings.HasPrefix(w, prefix) {
			out = append(out, strings.TrimSuffix(w, "]"))
		}
	}
	return strings.Join(out, " ")
}

// lineWith is the line of s starting with prefix.
func lineWith(s, prefix string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// The greeting waits for the auth service's handshake, in every protocol,
// for login_greeting_timeout (owner, 2026-12-05; #2830):
//   - nothing is said while the service is unreachable;
//   - past the timeout the client gets its protocol's "unavailable" and the
//     connection ends, with one Info line and a count by protocol;
//   - a service that answers within it gives the usual greeting, carrying
//     its list; gone after that, a login gets the usual temporary refusal.
func TestTheGreetingWaitsForTheAuthService(t *testing.T) {
	prevPoll := authHandshakePoll
	authHandshakePoll = 50 * time.Millisecond
	t.Cleanup(func() { authHandshakePoll = prevPoll })
	var logs syncBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	for _, tc := range []struct {
		p          Protocol
		unavail    string // the answer past the timeout
		greetEnd   string // the line that ends the greeting
		trigger    string // what makes the list visible, if not the greeting
		listLine   string
		want, gone string
		login      string // a login sent after the service is gone
		temporary  string
	}{
		{ProtocolIMAP, "* BYE [UNAVAILABLE]", "* OK", "", "* OK", "AUTH=PLAIN", "AUTH=LOGIN", "a1 LOGIN u p\r\n", "UNAVAILABLE"},
		{ProtocolPOP3, "-ERR [SYS/TEMP]", "+OK", "CAPA\r\n", "SASL", "PLAIN", "LOGIN", "USER u\r\nPASS p\r\n", "-ERR"},
		{ProtocolSubmission, "421 4.3.2", "220", "EHLO c.example\r\n", "250-AUTH", "PLAIN", "LOGIN", "AUTH PLAIN AHUAcA==\r\n", "4"},
		{ProtocolManageSieve, "BYE (TRYLATER)", "OK", "", `"SASL"`, "PLAIN", "LOGIN", "AUTHENTICATE \"PLAIN\" \"AHUAcA==\"\r\n", "NO"},
	} {
		t.Run(string(tc.p), func(t *testing.T) {
			// Unreachable for the whole timeout: "unavailable", then the end.
			logs.Reset()
			before := testutil.ToFloat64(metricAuthWaitRefused.WithLabelValues(string(tc.p), "timeout"))
			s := &Server{opts: testOpts(Options{Protocol: tc.p, AuthAddr: reservedDeadAddr(t),
				GreetingTimeout: 400 * time.Millisecond}), sessions: make(map[string][]*liveSession)}
			srv, cli := pipePair(t)
			go s.handleConn(srv)
			_ = cli.SetReadDeadline(time.Now().Add(3 * time.Second))
			r := bufio.NewReader(cli)
			start := time.Now()
			line, err := r.ReadString('\n')
			if err != nil || !strings.HasPrefix(line, tc.unavail) || strings.Contains(line, "PLAIN") {
				t.Fatalf("past the timeout: %q %v, want %q", line, err, tc.unavail)
			}
			if waited := time.Since(start); waited < 300*time.Millisecond {
				t.Fatalf("answered after %v, before the configured 400 ms", waited)
			}
			if _, err := r.ReadString('\n'); err == nil {
				t.Fatal("the connection stayed open after the answer")
			}
			if !strings.Contains(logs.String(), "level=INFO") || !strings.Contains(logs.String(), "no greeting") {
				t.Fatalf("no Info line: %s", logs.String())
			}
			if d := testutil.ToFloat64(metricAuthWaitRefused.WithLabelValues(string(tc.p), "timeout")) - before; d != 1 {
				t.Fatalf("%v timeouts counted for %s, want 1", d, tc.p)
			}

			// The service answers within the timeout: the usual greeting.
			addr := reservedDeadAddr(t)
			s = &Server{opts: testOpts(Options{Protocol: tc.p, AuthAddr: addr, BackendAddr: "127.0.0.1:1",
				GreetingTimeout: 3 * time.Second}), sessions: make(map[string][]*liveSession)}
			srv, cli = pipePair(t)
			go s.handleConn(srv)
			_ = cli.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			if n, _ := cli.Read(make([]byte, 1)); n != 0 {
				t.Fatal("a greeting went out with the auth service unreachable")
			}
			ctx, cancel := context.WithCancel(context.Background())
			srvAuth := protocol.NewServer([]protocol.Passdb{scramChain{}}, protocol.WithMechanisms([]string{"PLAIN"}))
			go srvAuth.ListenAndServe(ctx, addr, nil) //nolint:errcheck
			_ = cli.SetDeadline(time.Now().Add(5 * time.Second))
			r = bufio.NewReader(cli)
			text := readUntilJoined(t, r, tc.greetEnd)
			if tc.trigger != "" {
				cli.Write([]byte(tc.trigger)) //nolint:errcheck
				text += "\n" + readUntilJoined(t, r, map[Protocol]string{ProtocolPOP3: ".", ProtocolSubmission: "250 "}[tc.p])
			}
			if list := lineWith(text, tc.listLine); !strings.Contains(list, tc.want) || strings.Contains(list, tc.gone) {
				t.Fatalf("the list %q, want %s and no %s:\n%s", list, tc.want, tc.gone, text)
			}

			// The service goes away after the greeting: a temporary refusal.
			// Serve closes its listener on its own goroutine, so the test
			// waits until the address refuses: a redial that still reached
			// it would be answered, not refused.
			cancel()
			waitRefused(t, addr)
			s.closeAuthClient()
			cli.Write([]byte(tc.login)) //nolint:errcheck
			got := readLineT(t, r)
			if tc.p == ProtocolPOP3 {
				got = readLineT(t, r) // USER's +OK, then PASS's answer
			}
			if !strings.Contains(got, tc.temporary) {
				t.Fatalf("a login with the service gone: %q, want %q", got, tc.temporary)
			}
		})
	}
}

// syncBuffer is a bytes.Buffer safe for the logger's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// Past the bound on connections waiting for the auth handshake a connection
// is turned away at once with the protocol's temporary refusal, and no
// mechanism list (#2830).
func TestTheWaitForTheAuthServiceIsBounded(t *testing.T) {
	addr := reservedDeadAddr(t)
	for _, tc := range []struct {
		p    Protocol
		want string
	}{
		{ProtocolIMAP, "* BYE [UNAVAILABLE]"},
		{ProtocolPOP3, "-ERR [SYS/TEMP]"},
		{ProtocolSubmission, "421 4.3.2"},
		{ProtocolManageSieve, "BYE (TRYLATER)"},
	} {
		t.Run(string(tc.p), func(t *testing.T) {
			// A short greeting timeout lets the waiting connection end with
			// the row: left behind, it reads authHandshakePoll while the next
			// test sets it.
			s := &Server{opts: testOpts(Options{Protocol: tc.p, AuthAddr: addr, AuthWaitLimit: 1,
				GreetingTimeout: 500 * time.Millisecond}),
				sessions: make(map[string][]*liveSession)}
			first, _ := pipePair(t)
			waited := make(chan struct{})
			go func() { s.handleConn(first); close(waited) }()
			deadline := time.Now().Add(2 * time.Second)
			for authWaitingTotal.Load() < 1 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			srv, cli := pipePair(t)
			go s.handleConn(srv)
			_ = cli.SetReadDeadline(time.Now().Add(2 * time.Second))
			line, err := bufio.NewReader(cli).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, tc.want) || strings.Contains(line, "PLAIN") {
				t.Fatalf("past the bound: %q %v, want %q", line, err, tc.want)
			}
			first.Close() //nolint:errcheck
			<-waited
		})
	}
}

type refuseAll struct{}

func (refuseAll) Authenticate(string, string, string, string) (*protocol.AuthResponse, error) {
	return &protocol.AuthResponse{Result: protocol.AuthFail}, nil
}

// The wait is for a live auth service, not for one that answered once: a
// proxy that has greeted clients holds the next greeting when the service
// goes away, answers "unavailable" past the timeout, and greets with the new
// list once the service is back with another (#2830).
func TestTheGreetingFollowsALiveAuthService(t *testing.T) {
	prevPoll := authHandshakePoll
	authHandshakePoll = 20 * time.Millisecond
	t.Cleanup(func() { authHandshakePoll = prevPoll })
	for _, tc := range []struct {
		p                 Protocol
		unavail, greetEnd string
		trigger, listEnd  string
		listLine          string
	}{
		{ProtocolIMAP, "* BYE [UNAVAILABLE]", "* OK", "", "", "* OK"},
		{ProtocolPOP3, "-ERR [SYS/TEMP]", "+OK", "CAPA\r\n", ".", "SASL"},
		{ProtocolSubmission, "421 4.3.2", "220", "EHLO c.example\r\n", "250 ", "250-AUTH"},
		{ProtocolManageSieve, "BYE (TRYLATER)", "OK", "", "", `"SASL"`},
	} {
		t.Run(string(tc.p), func(t *testing.T) {
			o := authtest.NewOutage(t, refuseAll{})
			o.Start([]string{"PLAIN"})
			s := &Server{opts: testOpts(Options{Protocol: tc.p, AuthAddr: o.Addr, BackendAddr: "127.0.0.1:1",
				GreetingTimeout: 400 * time.Millisecond}), sessions: make(map[string][]*liveSession)}
			t.Cleanup(s.closeAuthClient)
			list := func() string {
				t.Helper()
				srv, cli := pipePair(t)
				go s.handleConn(srv)
				_ = cli.SetDeadline(time.Now().Add(5 * time.Second))
				r := bufio.NewReader(cli)
				text := readUntilJoined(t, r, tc.greetEnd)
				if tc.trigger != "" {
					cli.Write([]byte(tc.trigger)) //nolint:errcheck
					text += "\n" + readUntilJoined(t, r, tc.listEnd)
				}
				return lineWith(text, tc.listLine)
			}
			if l := list(); !strings.Contains(l, "PLAIN") || strings.Contains(l, "LOGIN") {
				t.Fatalf("first greeting's list: %q", l)
			}

			o.Stop()
			time.Sleep(200 * time.Millisecond) // the client reads the close
			srv, cli := pipePair(t)
			go s.handleConn(srv)
			_ = cli.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
			if n, _ := cli.Read(make([]byte, 1)); n != 0 {
				t.Fatal("greeted with the auth service gone")
			}
			_ = cli.SetReadDeadline(time.Now().Add(3 * time.Second))
			if line, err := bufio.NewReader(cli).ReadString('\n'); err != nil || !strings.HasPrefix(line, tc.unavail) {
				t.Fatalf("past the timeout: %q %v, want %q", line, err, tc.unavail)
			}

			o.Start([]string{"PLAIN", "LOGIN"})
			deadline := time.Now().Add(6 * time.Second)
			for {
				if cl, err := s.authClient(); err == nil && len(cl.Mechanisms()) > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the client did not reconnect")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if l := list(); !strings.Contains(l, "LOGIN") {
				t.Fatalf("back with another list, the greeting says %q", l)
			}
		})
	}
}

// The bound on waiting connections is the lower of the descriptor and the
// memory bound: on the stand (65 536 descriptors, 512 MiB, GOMEMLIMIT 90 %)
// memory decides it, not the 16 384 descriptors would allow (#2830).
func TestTheWaitBoundCountsMemory(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name   string
		nofile uint64
		mem    int64
		want   int64
	}{
		{"stand", 65536, 512 * mib * 9 / 10, 1843},
		{"descriptors decide", 1024, 512 * mib * 9 / 10, 256},
		{"no memory limit", 65536, math.MaxInt64, 16384},
		{"floor", 100, 8 * mib, 64},
		{"nothing known", 0, math.MaxInt64, 64},
	} {
		if got := waitLimitFrom(tc.nofile, tc.mem); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// waitRefused waits until addr no longer accepts a connection.
func waitRefused(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := (&net.Dialer{Timeout: 100 * time.Millisecond}).Dial("tcp", addr)
		if err != nil {
			return
		}
		_ = c.Close()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s still accepts connections after its server stopped", addr)
}
