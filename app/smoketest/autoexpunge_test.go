package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeExpiringIMAP is an IMAP server whose SELECT answers exists messages.
func fakeExpiringIMAP(t *testing.T, exists *atomic.Int32) *[]string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	var mu sync.Mutex
	verbs := &[]string{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck
				r := bufio.NewReader(conn)
				fmt.Fprintf(conn, "* OK fake\r\n") //nolint:errcheck
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					tag, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
					verb, _, _ := strings.Cut(rest, " ")
					verb = strings.ToUpper(verb)
					mu.Lock()
					*verbs = append(*verbs, verb)
					mu.Unlock()
					switch verb {
					case "APPEND":
						var n int
						fmt.Sscanf(rest[strings.LastIndex(rest, "{"):], "{%d}", &n) //nolint:errcheck
						fmt.Fprintf(conn, "+ go\r\n")                               //nolint:errcheck
						if _, err := io.ReadFull(r, make([]byte, n+2)); err != nil {
							return
						}
						fmt.Fprintf(conn, "%s OK done\r\n", tag) //nolint:errcheck
					case "SELECT":
						fmt.Fprintf(conn, "* %d EXISTS\r\n%s OK done\r\n", exists.Load(), tag) //nolint:errcheck
					case "LOGOUT":
						fmt.Fprintf(conn, "* BYE\r\n%s OK done\r\n", tag) //nolint:errcheck
						return
					default:
						fmt.Fprintf(conn, "%s OK done\r\n", tag) //nolint:errcheck
					}
				}
			}()
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	for _, f := range []struct {
		p *string
		v string
	}{{flagHost, host}, {flagIMAPHost, ""}, {flagIMAPSPort, port}, {flagIMAPTLS, "none"}} {
		old := *f.p
		*f.p = f.v
		t.Cleanup(func() { *f.p = old })
	}
	return verbs
}

// The row fills the rule's folder, logs out, finds one message in a new
// session, and deletes the folder; a folder still holding two fails it, and
// the folder still goes.
func TestCheckAutoexpunge(t *testing.T) {
	var exists atomic.Int32
	exists.Store(1)
	verbs := fakeExpiringIMAP(t, &exists)
	was := autoexpungeWait
	autoexpungeWait = 50 * time.Millisecond
	t.Cleanup(func() { autoexpungeWait = was })
	if err := checkAutoexpunge("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a server that answers it: %v", err)
	}
	if got := strings.Join(*verbs, ","); got != "LOGIN,CREATE,APPEND,APPEND,LOGOUT,LOGIN,SELECT,CLOSE,LOGIN,DELETE" {
		t.Errorf("IMAP verbs %s", got)
	}
	exists.Store(2)
	*verbs = (*verbs)[:0]
	err := checkAutoexpunge("u@x", "p")
	if err == nil || !strings.Contains(err.Error(), "holds 2 messages") {
		t.Errorf("a folder left with two answered %v", err)
	}
	if got := strings.Join(*verbs, ","); !strings.HasSuffix(got, "LOGIN,DELETE") {
		t.Errorf("a failing row left its folder: %s", got)
	}
}
