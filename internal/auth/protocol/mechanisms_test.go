package protocol

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// With auth.mechanisms set the handshake announces only the list, and an AUTH
// with a mechanism outside it is refused as unsupported, even one the chain
// could serve (#2830).
func TestTheServiceOffersAndRunsOnlyTheList(t *testing.T) {
	srv := NewServer([]Passdb{&stubPassdb{result: ResultOK}}, WithMechanisms([]string{"LOGIN"}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvLn := listenLocal(t)
	addr := srvLn.Addr().String()
	go srv.Serve(ctx, srvLn) //nolint:errcheck
	time.Sleep(20 * time.Millisecond)
	conn, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck
	sc := bufio.NewScanner(conn)
	var mechs []string
	for sc.Scan() {
		if l := sc.Text(); strings.HasPrefix(l, "MECH\t") {
			mechs = append(mechs, strings.Split(l, "\t")[1])
		} else if l == "DONE" {
			break
		}
	}
	if strings.Join(mechs, ",") != "LOGIN" {
		t.Fatalf("handshake announces %v, want [LOGIN]", mechs)
	}
	fmt.Fprintf(conn, "VERSION\t1\t0\nCPID\t1\n")
	resp := base64.StdEncoding.EncodeToString([]byte("\x00u\x00p"))
	fmt.Fprintf(conn, "AUTH\t7\tPLAIN\tservice=imap\tresp=%s\n", resp)
	for sc.Scan() {
		l := sc.Text()
		if strings.Contains(l, "\t7") {
			if !strings.HasPrefix(l, "FAIL\t7") || !strings.Contains(l, "unsupported-mechanism") {
				t.Fatalf("AUTH PLAIN outside the list: %q", l)
			}
			return
		}
	}
	t.Fatal("no answer to AUTH")
}
