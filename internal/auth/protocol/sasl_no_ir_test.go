package protocol

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A PLAIN or LOGIN client may leave the initial response out (RFC 4954 §4):
// PLAIN gets an empty challenge, LOGIN is asked for the name and then the
// password, and the credentials are judged as on the AUTH line (#3013).
func TestPasswordMechanismsWithoutAnInitialResponse(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, tc := range []struct {
		name  string
		lines []string // the AUTH line, then each CONT response
		want  []string // the prefix of each reply
	}{
		{"PLAIN", []string{"AUTH\t1\tPLAIN\tservice=smtp", "CONT\t1\t" + b64("\x00alice\x00secret")},
			[]string{"CONT\t1\t", "OK\t1\t"}},
		{"PLAIN wrong password", []string{"AUTH\t1\tPLAIN\tservice=smtp", "CONT\t1\t" + b64("\x00alice\x00WRONG")},
			[]string{"CONT\t1\t", "FAIL\t1"}},
		{"PLAIN not three fields", []string{"AUTH\t1\tPLAIN\tservice=smtp", "CONT\t1\t" + b64("alice")},
			[]string{"CONT\t1\t", "FAIL\t1\treason=bad-credentials"}},
		{"LOGIN", []string{"AUTH\t1\tLOGIN\tservice=smtp", "CONT\t1\t" + b64("alice"), "CONT\t1\t" + b64("secret")},
			[]string{"CONT\t1\t" + b64("Username:"), "CONT\t1\t" + b64("Password:"), "OK\t1\t"}},
		{"LOGIN wrong password", []string{"AUTH\t1\tLOGIN\tservice=smtp", "CONT\t1\t" + b64("alice"), "CONT\t1\t" + b64("WRONG")},
			[]string{"CONT\t1\t" + b64("Username:"), "CONT\t1\t" + b64("Password:"), "FAIL\t1"}},
		{"PLAIN with the initial response", []string{"AUTH\t1\tPLAIN\tservice=smtp\tresp=" + b64("\x00alice\x00secret")},
			[]string{"OK\t1\t"}},
		{"PLAIN with an empty initial response", []string{"AUTH\t1\tPLAIN\tservice=smtp\tresp="},
			[]string{"FAIL\t1\treason=bad-credentials"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer([]Passdb{&credPassdb{"alice", "secret"}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ln := listenLocal(t)
			go srv.Serve(ctx, ln) //nolint:errcheck
			time.Sleep(20 * time.Millisecond)
			conn, sc := dialAndHandshake(t, ln.Addr().String())
			defer conn.Close() //nolint:errcheck
			for i, line := range tc.lines {
				fmt.Fprintln(conn, line)
				if !sc.Scan() {
					t.Fatalf("no reply to %q: %v", line, sc.Err())
				}
				// A challenge is the whole line; a verdict is matched by its start.
				got := sc.Text()
				if strings.HasPrefix(tc.want[i], "CONT") && got != tc.want[i] || !strings.HasPrefix(got, tc.want[i]) {
					t.Fatalf("reply %d = %q, want %q", i, got, tc.want[i])
				}
			}
		})
	}
}
