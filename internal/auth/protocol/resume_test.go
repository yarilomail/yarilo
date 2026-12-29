package protocol

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// resumePassdb admits alice with "pw" and answers a lookup with fields; gone
// makes it not know her any more.
type resumePassdb struct {
	mu     sync.Mutex
	fields map[string]string
	gone   bool
}

func (p *resumePassdb) Authenticate(r *Request) (Result, error) {
	if r.Username == "alice" && r.Password == "pw" {
		return ResultOK, nil
	}
	return ResultFail, nil
}

func (p *resumePassdb) LookupPassdb(name string, _ sqlvars.Vars) (*PassdbAnswer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if name != "alice" || p.gone {
		return nil, nil
	}
	f := map[string]string{}
	for k, v := range p.fields {
		f[k] = v
	}
	return &PassdbAnswer{Fields: f}, nil
}

// liveSet is warden's session list for the test.
type liveSet struct {
	mu   sync.Mutex
	live map[string]bool
}

func (l *liveSet) Live(user, sid string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.live[user+"/"+sid], nil
}

func fieldOf(f []string, key string) string {
	for _, x := range f {
		if v, ok := strings.CutPrefix(x, key+"="); ok {
			return v
		}
	}
	return ""
}

// The ticket an AUTH OK carries opens the session again with RESUME, which
// answers a fresh token for the same user, session and service. RESUME
// refuses a ticket of another session, a session gone from warden, and a user
// the passdb no longer admits as a login would: unknown, nologin, outside
// allow_nets.
func TestResumeOpensTheSessionAgainOnlyWhileItHolds(t *testing.T) {
	pdb := &resumePassdb{fields: map[string]string{}}
	live := &liveSet{live: map[string]bool{"alice/s1": true}}
	ts := &memTokens{toks: map[string][3]string{}}
	s := serveVars(t, NewServer([]Passdb{pdb}, WithTokenStore(ts), WithResume([]byte("k"), live, "imap")))

	f := s.plainFields("alice", "pw", "service=imap\tsession=s1")
	ticket := fieldOf(f, "resume")
	if f[0] != "OK" || ticket == "" || fieldOf(f, "token") == "" {
		t.Fatalf("AUTH answered %q, want OK with token and resume", f)
	}
	resume := func(user, sid, tk, extra string) []string {
		return s.send("RESUME\t%d\tuser=" + user + "\tsession=" + sid + "\tticket=" + tk + "\tservice=imap\trip=192.0.2.7" + extra)
	}
	ok := resume("alice", "s1", ticket, "")
	tok := fieldOf(ok, "token")
	if ok[0] != "OK" || tok == "" {
		t.Fatalf("RESUME answered %q", ok)
	}
	if u, sid, svc, held := ts.Validate(tok); !held || u != "alice" || sid != "s1" || svc != "imap" {
		t.Fatalf("resume token holds %v for %q %q %q", held, u, sid, svc)
	}

	set := func(fields map[string]string, gone bool) {
		pdb.mu.Lock()
		pdb.fields, pdb.gone = fields, gone
		pdb.mu.Unlock()
	}
	for _, tc := range []struct {
		name, user, sid, ticket string
		fields                  map[string]string
		gone, dead              bool
	}{
		{"another session's ticket", "alice", "s2", ticket, nil, false, false},
		{"another user's ticket", "bob", "s1", ticket, nil, false, false},
		{"a made-up ticket", "alice", "s1", strings.Repeat("0", len(ticket)), nil, false, false},
		{"the session left warden", "alice", "s1", ticket, nil, false, true},
		{"the passdb no longer knows the user", "alice", "s1", ticket, nil, true, false},
		{"nologin", "alice", "s1", ticket, map[string]string{"nologin": "y"}, false, false},
		{"outside allow_nets", "alice", "s1", ticket, map[string]string{"allow_nets": "10.0.0.0/8"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set(tc.fields, tc.gone)
			live.mu.Lock()
			live.live["alice/s1"] = !tc.dead
			live.live["alice/s2"] = true
			live.mu.Unlock()
			if f := resume(tc.user, tc.sid, tc.ticket, ""); f[0] != "FAIL" {
				t.Errorf("RESUME answered %q, want FAIL", f)
			}
		})
	}
	set(map[string]string{"allow_nets": "10.0.0.0/8,192.0.2.0/24"}, false)
	live.mu.Lock()
	live.live["alice/s1"] = true
	live.mu.Unlock()
	if f := resume("alice", "s1", ticket, ""); f[0] != "OK" {
		t.Errorf("inside allow_nets: RESUME answered %q, want OK", f)
	}
}

// A ticket goes only with a session of a service whose survival is on, and
// RESUME opens only such a session: a ticket of one service does not open a
// session of another.
func TestResumeTicketsFollowTheServices(t *testing.T) {
	live := &liveSet{live: map[string]bool{"alice/s1": true, "alice/s2": true}}
	ts := &memTokens{toks: map[string][3]string{}}
	s := serveVars(t, NewServer([]Passdb{&resumePassdb{fields: map[string]string{}}}, WithTokenStore(ts),
		WithResume([]byte("k"), live, "managesieve")))

	if f := s.plainFields("alice", "pw", "service=imap\tsession=s1"); f[0] != "OK" || fieldOf(f, "resume") != "" {
		t.Fatalf("imap AUTH answered %q, want OK without resume", f)
	}
	f := s.plainFields("alice", "pw", "service=managesieve\tsession=s2")
	ticket := fieldOf(f, "resume")
	if f[0] != "OK" || ticket == "" {
		t.Fatalf("managesieve AUTH answered %q, want OK with resume", f)
	}
	if f := s.send("RESUME\t%d\tuser=alice\tsession=s2\tticket=" + ticket + "\tservice=imap"); f[0] != "FAIL" || fieldOf(f, "reason") != "service" {
		t.Errorf("RESUME of an imap session answered %q, want FAIL reason=service", f)
	}
	ok := s.send("RESUME\t%d\tuser=alice\tsession=s2\tticket=" + ticket + "\tservice=managesieve")
	if u, sid, svc, held := ts.Validate(fieldOf(ok, "token")); ok[0] != "OK" || !held || u != "alice" || sid != "s2" || svc != "managesieve" {
		t.Errorf("RESUME of the managesieve session answered %q, token %v for %q %q %q", ok, held, u, sid, svc)
	}
}

// No service named: no ticket, and RESUME refused.
func TestResumeWithNoServiceIssuesNoTicket(t *testing.T) {
	ts := &memTokens{toks: map[string][3]string{}}
	s := serveVars(t, NewServer([]Passdb{&resumePassdb{}}, WithTokenStore(ts), WithResume([]byte("k"), &liveSet{})))
	if f := s.plainFields("alice", "pw", "service=imap\tsession=s1"); f[0] != "OK" || fieldOf(f, "resume") != "" {
		t.Fatalf("AUTH answered %q, want OK without resume", f)
	}
	if f := s.send("RESUME\t%d\tuser=alice\tsession=s1\tticket=x\tservice=imap"); f[0] != "FAIL" {
		t.Fatalf("RESUME answered %q, want FAIL", f)
	}
}

// Without a key the service issues no ticket and refuses RESUME.
func TestResumeOffIssuesNoTicket(t *testing.T) {
	ts := &memTokens{toks: map[string][3]string{}}
	s := serveVars(t, NewServer([]Passdb{&resumePassdb{}}, WithTokenStore(ts), WithResume(nil, &liveSet{}, "imap")))
	f := s.plainFields("alice", "pw", "service=imap\tsession=s1")
	if f[0] != "OK" || fieldOf(f, "resume") != "" {
		t.Fatalf("AUTH answered %q, want OK without resume", f)
	}
	if f := s.send("RESUME\t%d\tuser=alice\tsession=s1\tticket=x\tservice=imap"); f[0] != "FAIL" {
		t.Fatalf("RESUME answered %q, want FAIL", f)
	}
}

// A ticket is bound to the peer's certificate identity: the same user and
// session give another ticket for another role, and the identity is the
// certificate's common name, read through the connection wrappers.
func TestTheTicketIsBoundToThePeerRole(t *testing.T) {
	r := &resumeConf{key: []byte("k")}
	if r.ticket("alice", "s1", "cn:imap-login") == r.ticket("alice", "s1", "cn:pop3-login") {
		t.Fatal("two roles got one ticket")
	}
	if r.ticket("alice", "s1", "") == r.ticket("alice", "s", "1") {
		t.Fatal("fields run into each other")
	}
	for _, cn := range []string{"imap-login", "pop3-login"} {
		if got := peerOver(t, cn); got != "cn:"+cn {
			t.Errorf("identity over mTLS %q, want cn:%s", got, cn)
		}
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if got := peerIdentity(&syncConn{Conn: a}); got != "" {
		t.Errorf("identity without TLS %q, want empty", got)
	}
}

// peerOver is the identity the server side of an mTLS connection sees when
// the client shows a certificate with common name cn.
func peerOver(t *testing.T, cn string) string {
	t.Helper()
	raw, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(raw, &tls.Config{Certificates: []tls.Certificate{selfCert(t, "auth")},
		ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS13})
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- "accept: " + err.Error()
			return
		}
		defer c.Close()
		if err := c.(*tls.Conn).HandshakeContext(context.Background()); err != nil {
			got <- "handshake: " + err.Error()
			return
		}
		got <- peerIdentity(&syncConn{Conn: c})
	}()
	c, err := (&tls.Dialer{Config: &tls.Config{Certificates: []tls.Certificate{selfCert(t, cn)},
		InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}).DialContext(t.Context(), "tcp", ln.Addr().String()) //nolint:gosec // a test peer
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.(*tls.Conn).HandshakeContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	return <-got
}

// plainFields runs a PLAIN login and returns its whole answer.
func (s *varsSession) plainFields(user, pw, extra string) []string {
	resp := base64.StdEncoding.EncodeToString([]byte("\x00" + user + "\x00" + pw))
	return s.send("AUTH\t%d\tPLAIN\tresp=%s\t%s", resp, extra)
}

// selfCert is a self-signed certificate with common name cn.
func selfCert(t *testing.T, cn string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// Over mTLS the ticket holds for the role it was issued to, on any of its
// connections, and for no other role.
func TestATicketHoldsOnlyForItsRole(t *testing.T) {
	ts := &memTokens{toks: map[string][3]string{}}
	srv := NewServer([]Passdb{&resumePassdb{fields: map[string]string{}}}, WithTokenStore(ts),
		WithResume([]byte("k"), &liveSet{live: map[string]bool{"alice/s1": true}}, "imap"))
	raw, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := tls.NewListener(raw, &tls.Config{Certificates: []tls.Certificate{selfCert(t, "auth")},
		ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS13})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx, ln) //nolint:errcheck
	dial := func(cn string) *varsSession {
		c, err := (&tls.Dialer{Config: &tls.Config{Certificates: []tls.Certificate{selfCert(t, cn)},
			InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}}).DialContext(t.Context(), "tcp", ln.Addr().String()) //nolint:gosec // a test peer
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })                 //nolint:errcheck
		c.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
		fmt.Fprintf(c, "VERSION\t1\t0\n")
		s := &varsSession{t: t, conn: c, rd: bufio.NewReader(c)}
		for s.line() != "DONE" {
		}
		return s
	}
	ticket := fieldOf(dial("imap-login").plainFields("alice", "pw", "service=imap\tsession=s1"), "resume")
	if ticket == "" {
		t.Fatal("no ticket over mTLS")
	}
	for _, tc := range []struct{ cn, want string }{{"pop3-login", "FAIL"}, {"imap-login", "OK"}} {
		f := dial(tc.cn).send("RESUME\t%d\tuser=alice\tsession=s1\tticket=" + ticket + "\tservice=imap")
		if f[0] != tc.want {
			t.Errorf("RESUME from %s answered %q, want %s", tc.cn, f, tc.want)
		}
	}
}
