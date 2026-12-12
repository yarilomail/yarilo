package lmtplogin

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
)

// startKillingDirector answers every LOOKUP as a director does while the user
// is being moved: the retryable reason=killing.
func startKillingDirector(t *testing.T) string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck
				fmt.Fprintf(conn, "VERSION\tyarilo-director\t1\t0\nDONE\n")
				rd := bufio.NewReader(conn)
				for {
					line, err := rd.ReadString('\n')
					if err != nil {
						return
					}
					fields := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
					if fields[0] == "LOOKUP" && len(fields) > 1 {
						fmt.Fprintf(conn, "FAIL\t%s\treason=killing\n", fields[1])
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// A recipient whose mailbox is being moved is deferred, never refused: the
// sending MTA keeps the message and retries after the move.
func TestRcptForAMailboxBeingMovedIsDeferred(t *testing.T) {
	proxyAddr := startLMTPLogin(t, testOpts(Options{
		Hostname:     "test.local",
		DirectorAddr: startKillingDirector(t),
	}))
	mta := dialMTA(t, proxyAddr)
	mta.lmtpHandshake(t)
	mta.mailFrom(t, "sender@example.com")
	if code := mta.tryRcpt(t, "alice@example.com"); code != 451 {
		t.Fatalf("RCPT for a mailbox being moved = %d, want 451", code)
	}
}
