package login

import (
	"bufio"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/memory"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// oneConn is a listener that hands over one connection, then waits.
type oneConn struct {
	c    chan net.Conn
	done chan struct{}
}

func (l *oneConn) Accept() (net.Conn, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// An address a client names in IMAP ID counts only from a peer trusted to
// forward one: the backend offers METADATA to the webmail's network, and a
// client outside the trusted networks that names an address in it is served
// as the address it connects from.
func TestAnAddressNamedInIDCountsOnlyFromATrustedPeer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trusted string
		want    bool
	}{
		{"trusted peer", "127.0.0.0/8", true},
		{"untrusted peer", "192.0.2.0/24", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			md, err := dict.Open(dict.Config{Driver: "memory"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = md.Close() })
			backend := imapserver.New(imapserver.Options{
				Mailbox: maildir.New(), Index: file.New(),
				Resolver:         &mailbox.Resolver{Root: dir, HomeTemplate: "%d/%n"},
				MetadataDict:     md,
				MetadataNetworks: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")},
			})
			bl, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { bl.Close() })
			served := &oneConn{c: make(chan net.Conn, 1), done: make(chan struct{})}
			t.Cleanup(func() { close(served.done) })
			addr := make(chan string, 1)
			go func() {
				c, err := bl.Accept()
				if err != nil {
					return
				}
				p, err := loginproto.Parse(bufio.NewReader(c))
				if err != nil {
					c.Close()
					return
				}
				addr <- p.Addr
				served.c <- loginproto.NewPreambleConnFrom(c, "alice@test.com", filepath.Join(dir, "test.com", "alice"), p.SessionID,
					&net.TCPAddr{IP: net.ParseIP(p.Addr)})
			}()
			go backend.Serve(served) //nolint:errcheck

			_, nets, _ := net.ParseCIDR(tc.trusted)
			srv := New(testOpts(Options{Protocol: ProtocolIMAP, AuthAddr: startOKAuthWith(t, ""), BackendAddr: bl.Addr().String(),
				LocalIP: "127.0.0.1", XClient: true, XClientNets: []*net.IPNet{nets}}))
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })
			go srv.Serve(ln) //nolint:errcheck

			c, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })
			c.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
			rd := bufio.NewReader(c)
			until := func(tag string) string {
				var b strings.Builder
				for {
					l, err := rd.ReadString('\n')
					if err != nil {
						t.Fatalf("read: %v (so far %q)", err, b.String())
					}
					b.WriteString(l)
					if strings.HasPrefix(l, tag+" ") {
						return b.String()
					}
				}
			}
			rd.ReadString('\n') //nolint:errcheck
			fmt.Fprint(c, "i ID (\"name\" \"webmail\" \"x-originating-ip\" \"203.0.113.5\")\r\n")
			until("i")
			fmt.Fprint(c, "l LOGIN alice secret\r\n")
			if out := until("l"); !strings.Contains(out, "l OK") {
				t.Fatalf("login:\n%s", out)
			}
			wantAddr := "127.0.0.1"
			if tc.want {
				wantAddr = "203.0.113.5"
			}
			if got := <-addr; got != wantAddr {
				t.Fatalf("the backend was told the client is %q, want %q", got, wantAddr)
			}
			fmt.Fprint(c, "c CAPABILITY\r\n")
			out := until("c")
			if got := strings.Contains(out, " METADATA"); got != tc.want {
				t.Fatalf("METADATA offered %v, want %v:\n%s", got, tc.want, out)
			}
		})
	}
}
