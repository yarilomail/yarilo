package login

import (
	"bufio"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	yauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/warden"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// startQuittingPOP3Backend takes the preamble, accepts the login and answers
// QUIT with +OK and a close, as the POP3 server does.
func startQuittingPOP3Backend(t *testing.T) string {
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
				rd := bufio.NewReader(c)
				if _, err := rd.ReadString('\n'); err != nil {
					return
				}
				c.Write([]byte("+OK yarilo POP3 server ready\r\n")) //nolint:errcheck
				for {
					line, err := rd.ReadString('\n')
					if err != nil {
						return
					}
					if strings.EqualFold(strings.TrimSpace(line), "QUIT") {
						c.Write([]byte("+OK yarilo signing off\r\n")) //nolint:errcheck
						return
					}
					c.Write([]byte("-ERR unknown\r\n")) //nolint:errcheck
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

// A client's QUIT through the login pod ends with the client's connection
// closed at once, the backend's close passed on.
func TestPOP3QUITThroughTheLoginPodClosesTheConnection(t *testing.T) {
	wardenAddr, _ := startWardenWithHandle(t)
	s := &Server{
		opts: testOpts(Options{
			Protocol:     ProtocolPOP3,
			AuthAddr:     startOKAuth(t),
			AuthClient:   yauth.OptionsFrom(config.Defaults().AuthClient),
			WardenAddr:   wardenAddr,
			WardenClient: warden.PoolOptions{DialTimeout: time.Second, Attempts: 2, SessionTTL: time.Minute},
			WardenConns:  4,
			BackendAddr:  startQuittingPOP3Backend(t),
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
	crd.ReadString('\n') //nolint:errcheck // greeting
	for _, cmd := range []string{"USER alice", "PASS secret"} {
		cli.Write([]byte(cmd + "\r\n")) //nolint:errcheck
		if line, err := crd.ReadString('\n'); err != nil || !strings.HasPrefix(line, "+OK") {
			t.Fatalf("%s: %q %v", cmd, line, err)
		}
	}
	cli.Write([]byte("QUIT\r\n")) //nolint:errcheck
	if line, err := crd.ReadString('\n'); err != nil || !strings.HasPrefix(line, "+OK") {
		t.Fatalf("QUIT: %q %v", line, err)
	}
	cli.SetReadDeadline(time.Now().Add(time.Second)) //nolint:errcheck
	if _, err := crd.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("after QUIT the connection is still open a second later: %v", err)
	}
}
