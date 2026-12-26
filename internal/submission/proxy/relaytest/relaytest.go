// Package relaytest is an SMTP relay on a local port that drops the link at a
// chosen stage, for tests of what a sender makes of each break (#2998).
package relaytest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
)

// The stages a relay can drop the link at. None queues every message.
const (
	None          = ""
	BeforeMail    = "before MAIL"
	AfterRcpt     = "after RCPT"
	MidData       = "mid DATA"
	AfterFinalDot = "after the final dot"
)

// Relay is a running relay; Queued counts the messages it answered 250 for.
type Relay struct {
	Host   string
	Port   int
	queued atomic.Int64
}

// Queued is how many messages the relay took and answered for.
func (r *Relay) Queued() int { return int(r.queued.Load()) }

// Start runs a relay that drops each connection at stage. MidData reads 1 KiB of
// the body and closes with the rest unread, so the sender's writes fail.
func Start(t *testing.T, stage string) *Relay {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("relaytest: listener address %v is not TCP", ln.Addr())
	}
	r := &Relay{Host: addr.IP.String(), Port: addr.Port}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(conn, stage)
		}
	}()
	return r
}

// Serve speaks the relay's side on conn until stage, for a test that brings
// its own connection.
func (r *Relay) Serve(conn net.Conn, stage string) { r.serve(conn, stage) }

func (r *Relay) serve(conn net.Conn, stage string) {
	defer conn.Close()
	in := bufio.NewReader(conn)
	reply := func(s string) { _, _ = fmt.Fprint(conn, s+"\r\n") }
	reply("220 relay.test ESMTP")
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			reply("250 relay.test")
		case strings.HasPrefix(cmd, "MAIL"):
			if stage == BeforeMail {
				return
			}
			reply("250 2.1.0 Ok")
		case strings.HasPrefix(cmd, "RCPT"):
			reply("250 2.1.5 Ok")
		case cmd == "DATA":
			if stage == AfterRcpt {
				return
			}
			reply("354 End data with <CR><LF>.<CR><LF>")
			if stage == MidData {
				_, _ = io.ReadFull(in, make([]byte, 1024))
				return
			}
			for {
				l, err := in.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
			}
			if stage == AfterFinalDot {
				return
			}
			r.queued.Add(1)
			reply("250 2.0.0 Ok: queued")
		case cmd == "QUIT":
			reply("221 2.0.0 Bye")
			return
		default:
			reply("502 5.5.2 Error: command not recognized")
		}
	}
}
