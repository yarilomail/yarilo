package login

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	yauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/config"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// startPOP3Backend accepts a proxied session, reads the preamble, and answers
// with first -- the one line the proxy reads before it replies to the client.
func startPOP3Backend(t *testing.T, first string) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close() //nolint:errcheck
				// One line: the preamble is a single LF-terminated record.
				rd := bufio.NewReader(c)
				if _, err := rd.ReadString('\n'); err != nil {
					return
				}
				c.Write([]byte(first)) //nolint:errcheck
				// Then, as a backend does, read on until the leg closes.
				io.Copy(io.Discard, rd) //nolint:errcheck
			}(c)
		}
	}()
	return ln.Addr().String()
}

// The reply to PASS is the backend's own answer, not a success this pod invented
// with the refusal arriving one command later (#1776).
func TestThePASSReplyIsTheBackendsOwnAnswer(t *testing.T) {
	const refusal = "-ERR [IN-USE] mailbox already in use, try again later\r\n"
	cases := []struct {
		name  string
		first string
		want  string
		deny  string
	}{
		{"refused", refusal, "-ERR [IN-USE] mailbox already in use, try again later", "+OK"},
		{"accepted", "+OK yarilo POP3 server ready\r\n", "+OK Logged in", "-ERR"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wardenAddr, _ := startWardenWithHandle(t)
			authAddr := startOKAuth(t)
			s := &Server{
				opts: testOpts(Options{
					Protocol:     ProtocolPOP3,
					AuthAddr:     authAddr,
					AuthClient:   yauth.OptionsFrom(config.Defaults().AuthClient),
					WardenAddr:   wardenAddr,
					WardenClient: warden.PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: time.Minute},
					WardenConns:  4,
					BackendAddr:  startPOP3Backend(t, c.first),
				}),
				sessions: make(map[string][]*liveSession),
			}
			shutdownAtEnd(t, s)
			t.Cleanup(func() {
				if s.wardenPool != nil {
					s.wardenPool.Close()
				}
			})

			srv, cli := pipePair(t)
			startSession(t, s, srv)
			cli.SetDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck
			crd := bufio.NewReader(cli)
			crd.ReadString('\n') //nolint:errcheck // the proxy's own greeting

			cli.Write([]byte("USER alice\r\n"))  //nolint:errcheck
			crd.ReadString('\n')                 //nolint:errcheck
			cli.Write([]byte("PASS secret\r\n")) //nolint:errcheck
			got, err := crd.ReadString('\n')
			if err != nil {
				t.Fatalf("read the PASS reply: %v", err)
			}
			got = strings.TrimRight(got, "\r\n")
			if got != c.want {
				t.Errorf("the reply to PASS is %q, want %q", got, c.want)
			}
			if strings.HasPrefix(got, c.deny) {
				t.Errorf("the reply to PASS starts with %q, which is the answer this pod made up", c.deny)
			}
		})
	}
}

// One session, one result: a declined session is counted as declined and not
// also as routed ok (#1776).
func TestADeclinedSessionIsCountedOnce(t *testing.T) {
	wardenAddr, _ := startWardenWithHandle(t)
	s := &Server{
		opts: testOpts(Options{
			Protocol:     ProtocolPOP3,
			AuthAddr:     startOKAuth(t),
			AuthClient:   yauth.OptionsFrom(config.Defaults().AuthClient),
			WardenAddr:   wardenAddr,
			WardenClient: warden.PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: time.Minute},
			WardenConns:  4,
			BackendAddr:  startPOP3Backend(t, "-ERR [IN-USE] mailbox already in use, try again later\r\n"),
		}),
		sessions: make(map[string][]*liveSession),
	}
	shutdownAtEnd(t, s)
	t.Cleanup(func() {
		if s.wardenPool != nil {
			s.wardenPool.Close()
		}
	})
	proto := string(ProtocolPOP3)
	okBefore := testutil.ToFloat64(resultTotal.WithLabelValues(proto, "ok"))
	declinedBefore := testutil.ToFloat64(resultTotal.WithLabelValues(proto, "backend_declined"))

	srv, cli := pipePair(t)
	startSession(t, s, srv)
	cli.SetDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck
	crd := bufio.NewReader(cli)
	crd.ReadString('\n')                 //nolint:errcheck
	cli.Write([]byte("USER alice\r\n"))  //nolint:errcheck
	crd.ReadString('\n')                 //nolint:errcheck
	cli.Write([]byte("PASS secret\r\n")) //nolint:errcheck
	if _, err := crd.ReadString('\n'); err != nil {
		t.Fatalf("read the PASS reply: %v", err)
	}

	if got := testutil.ToFloat64(resultTotal.WithLabelValues(proto, "ok")) - okBefore; got != 0 {
		t.Errorf("a declined session moved result=ok by %v, want 0", got)
	}
	if got := testutil.ToFloat64(resultTotal.WithLabelValues(proto, "backend_declined")) - declinedBefore; got != 1 {
		t.Errorf("result=backend_declined moved by %v, want 1", got)
	}
}
