package main

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMXTransaction takes a PROXY header and one message, and keeps the
// header's client and the envelope; rcptReply is its answer to RCPT TO.
func fakeMXTransaction(t *testing.T, rcptReply string) (host, port string, envelope func() []string) {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	var mu sync.Mutex
	var got []string
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close() //nolint:errcheck
		r := bufio.NewReader(conn)
		proxy, err := r.ReadString('\n')
		if err != nil {
			return
		}
		mu.Lock()
		got = append(got, strings.Fields(proxy)[0]+" "+strings.Fields(proxy)[2])
		mu.Unlock()
		fmt.Fprintf(conn, "220 fake-mx ESMTP\r\n") //nolint:errcheck
		data := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if data {
				if line == "." {
					data = false
					fmt.Fprintf(conn, "250 queued\r\n") //nolint:errcheck
				}
				continue
			}
			verb := strings.ToUpper(strings.SplitN(line, ":", 2)[0])
			switch {
			case strings.HasPrefix(verb, "EHLO"):
				fmt.Fprintf(conn, "250-fake-mx\r\n250 8BITMIME\r\n") //nolint:errcheck
			case verb == "MAIL FROM":
				mu.Lock()
				got = append(got, line)
				mu.Unlock()
				fmt.Fprintf(conn, "250 ok\r\n") //nolint:errcheck
			case verb == "RCPT TO":
				mu.Lock()
				got = append(got, line)
				mu.Unlock()
				fmt.Fprintf(conn, "%s\r\n", rcptReply) //nolint:errcheck
			case verb == "DATA":
				data = true
				fmt.Fprintf(conn, "354 go on\r\n") //nolint:errcheck
			default:
				fmt.Fprintf(conn, "221 bye\r\n") //nolint:errcheck
				return
			}
		}
	}()
	host, port, err = net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	return host, port, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

// The probe goes as an outside client to the alias, not to the mailbox behind
// it, from a sender of its domain; a refused recipient fails with its reply.
func TestTheAliasProbeIsAddressedToTheAlias(t *testing.T) {
	old := *flagAliasRcpt
	*flagAliasRcpt = "limit42@d00001.test"
	t.Cleanup(func() { *flagAliasRcpt = old })
	for _, row := range []struct {
		name, rcptReply, wantErr string
	}{
		{"accepted", "250 ok", ""},
		{"over the limit", "450 4.7.1 <limit42@d00001.test>: Recipient address rejected: limit", "450 4.7.1"},
	} {
		t.Run(row.name, func(t *testing.T) {
			host, port, envelope := fakeMXTransaction(t, row.rcptReply)
			pointMXAt(t, host, "")
			oldPort := *flagProxyPort
			*flagProxyPort = port
			t.Cleanup(func() { *flagProxyPort = oldPort })
			err := mxAliasSend("xalias-test")
			if row.wantErr == "" && err != nil {
				t.Fatalf("mxAliasSend: %v", err)
			}
			if row.wantErr != "" && (err == nil || !strings.Contains(err.Error(), row.wantErr)) {
				t.Fatalf("mxAliasSend = %v, want an error with %q", err, row.wantErr)
			}
			want := []string{"PROXY 203.0.113.7", "MAIL FROM:<proxy-probe@d00001.test>", "RCPT TO:<limit42@d00001.test>"}
			if got := envelope(); strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("envelope %q, want %q", got, want)
			}
		})
	}
}

// One probe in INBOX or in Junk passes: spam policy may file it into Junk.
// None, or two in one folder, fails.
func TestTheAliasProbeIsFoundInItsMailbox(t *testing.T) {
	old := *flagTimeout
	*flagTimeout = 50 * time.Millisecond
	t.Cleanup(func() { *flagTimeout = old })
	for _, row := range []struct {
		name    string
		probes  map[string]int
		wantErr string
	}{
		{"in INBOX", map[string]int{"INBOX": 1}, ""},
		{"in Junk", map[string]int{"Junk": 1}, ""},
		{"nowhere", map[string]int{}, "never became visible"},
		{"twice in INBOX", map[string]int{"INBOX": 2}, "2 messages in INBOX"},
	} {
		t.Run(row.name, func(t *testing.T) {
			err := aliasProbeInMailbox(folderServer(t, row.probes), "xalias-test")
			if row.wantErr == "" && err != nil {
				t.Fatalf("aliasProbeInMailbox: %v", err)
			}
			if row.wantErr != "" && (err == nil || !strings.Contains(err.Error(), row.wantErr)) {
				t.Fatalf("aliasProbeInMailbox = %v, want an error with %q", err, row.wantErr)
			}
		})
	}
}
