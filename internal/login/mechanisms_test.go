package login

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-sasl"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

// scramChain is a passdb that can serve SCRAM, so the real service announces
// it; the logins themselves are not under test here.
type scramChain struct{}

func (scramChain) Authenticate(*protocol.Request) (protocol.Result, error) {
	return protocol.ResultNext, nil
}
func (scramChain) LookupSCRAMSha256(string) (*sasl.ScramCredentials, error) {
	return nil, nil
}
func (scramChain) LookupSCRAMSha1(string) (*sasl.ScramCredentials, error) { return nil, nil }

// realService runs yarilo-auth's protocol server with auth.mechanisms set to
// mechs (nil: unset), and answers a dialer to it.
func realService(t *testing.T, mechs []string) relayDialer {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() //nolint:errcheck
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := protocol.NewServer([]protocol.Passdb{scramChain{}}, protocol.WithMechanisms(mechs))
	go srv.ListenAndServe(ctx, addr, nil) //nolint:errcheck
	time.Sleep(30 * time.Millisecond)
	return relayTo(t, addr)
}

// session runs one protocol's pre-auth loop over a pipe and hands back the
// client end.
func session(t *testing.T, p Protocol, rc relayContext) (net.Conn, *bufio.Reader) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() }) //nolint:errcheck
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		_, _, _, _ = extractPreamble(server, bufio.NewReader(server), p, nil, testOpts(Options{Protocol: p}), rc)
	}()
	return client, bufio.NewReader(client)
}

func readLineT(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	l, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return strings.TrimRight(l, "\r\n")
}

// readUntilJoined reads lines up to the first one starting with stop, joined.
func readUntilJoined(t *testing.T, r *bufio.Reader, stop string) string {
	t.Helper()
	var out []string
	for {
		l := readLineT(t, r)
		out = append(out, l)
		if strings.HasPrefix(l, stop) {
			return strings.Join(out, "\n")
		}
	}
}

// What each login proxy offers is what auth.mechanisms lists, the same in
// IMAP, POP3, submission and ManageSieve; a mechanism outside it is refused as
// unsupported; and with the key unset the lists are those of develop before
// it (#2830).
func TestTheProxiesOfferAuthMechanisms(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		mechs                   []string
		imap, pop3, smtp, sieve string // the advertised list
		refuse                  string // a mechanism outside the list
	}{
		// As develop answered before the key existed.
		{"unset", nil,
			"AUTH=PLAIN AUTH=LOGIN AUTH=SCRAM-SHA-1 AUTH=SCRAM-SHA-256", "SASL PLAIN LOGIN SCRAM-SHA-1 SCRAM-SHA-256",
			"250-AUTH PLAIN LOGIN SCRAM-SHA-1 SCRAM-SHA-256", `"SASL" "PLAIN LOGIN SCRAM-SHA-1 SCRAM-SHA-256"`, ""},
		{"SCRAM only", []string{"SCRAM-SHA-256"},
			"AUTH=SCRAM-SHA-256", "SASL SCRAM-SHA-256",
			"250-AUTH SCRAM-SHA-256", `"SASL" "SCRAM-SHA-256"`, "PLAIN"},
		{"no SCRAM-SHA-1, no LOGIN", []string{"PLAIN", "SCRAM-SHA-256"},
			"AUTH=PLAIN AUTH=SCRAM-SHA-256", "SASL PLAIN SCRAM-SHA-256",
			"250-AUTH PLAIN SCRAM-SHA-256", `"SASL" "PLAIN SCRAM-SHA-256"`, "LOGIN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc := relayContext{dial: realService(t, tc.mechs), sessionID: "s1"}

			// IMAP: the greeting's capabilities.
			c, r := session(t, ProtocolIMAP, rc)
			greet := readLineT(t, r)
			if got := authOf(greet, "AUTH="); got != tc.imap {
				t.Errorf("IMAP offers %q, want %q (%s)", got, tc.imap, greet)
			}
			if tc.refuse != "" {
				c.Write([]byte("a1 AUTHENTICATE " + tc.refuse + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.Contains(l, "a1 NO Unsupported mechanism") {
					t.Errorf("IMAP AUTHENTICATE %s: %q", tc.refuse, l)
				}
				if tc.refuse == "PLAIN" {
					if !strings.Contains(greet, "LOGINDISABLED") {
						t.Errorf("IMAP without PLAIN does not say LOGINDISABLED: %q", greet)
					}
					c.Write([]byte("a2 LOGIN u p\r\n")) //nolint:errcheck
					if l := readLineT(t, r); !strings.Contains(l, "a2 NO [CANNOT]") {
						t.Errorf("IMAP LOGIN without PLAIN: %q", l)
					}
				}
			}

			// POP3: CAPA's SASL line, and USER with PLAIN.
			c, r = session(t, ProtocolPOP3, rc)
			readLineT(t, r)
			c.Write([]byte("CAPA\r\n")) //nolint:errcheck
			capa := readUntilJoined(t, r, ".")
			if got := lineWith(capa, "SASL"); got != tc.pop3 {
				t.Errorf("POP3 offers %q, want %q", got, tc.pop3)
			}
			if tc.refuse != "" {
				c.Write([]byte("AUTH " + tc.refuse + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.HasPrefix(l, "-ERR Unknown authentication mechanism") {
					t.Errorf("POP3 AUTH %s: %q", tc.refuse, l)
				}
				if tc.refuse == "PLAIN" {
					if strings.Contains(capa, "\nUSER") {
						t.Errorf("POP3 without PLAIN offers USER:\n%s", capa)
					}
					c.Write([]byte("USER u\r\n")) //nolint:errcheck
					if l := readLineT(t, r); !strings.HasPrefix(l, "-ERR") {
						t.Errorf("POP3 USER without PLAIN: %q", l)
					}
				}
			}

			// Submission: the EHLO AUTH line.
			c, r = session(t, ProtocolSubmission, rc)
			readLineT(t, r)
			c.Write([]byte("EHLO client.example\r\n")) //nolint:errcheck
			ehlo := readUntilJoined(t, r, "250 ")
			if got := lineWith(ehlo, "250-AUTH"); got != tc.smtp {
				t.Errorf("submission offers %q, want %q", got, tc.smtp)
			}
			if tc.refuse != "" {
				c.Write([]byte("AUTH " + tc.refuse + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.HasPrefix(l, "504 5.7.4") {
					t.Errorf("submission AUTH %s: %q", tc.refuse, l)
				}
			}

			// ManageSieve: the greeting's SASL line.
			c, r = session(t, ProtocolManageSieve, rc)
			greeting := readUntilJoined(t, r, "OK")
			if got := lineWith(greeting, `"SASL"`); got != tc.sieve {
				t.Errorf("ManageSieve offers %q, want %q", got, tc.sieve)
			}
			if tc.refuse != "" {
				c.Write([]byte(`AUTHENTICATE "` + tc.refuse + `"` + "\r\n")) //nolint:errcheck
				if l := readLineT(t, r); !strings.Contains(l, "Unsupported mechanism") {
					t.Errorf("ManageSieve AUTHENTICATE %s: %q", tc.refuse, l)
				}
			}
		})
	}
}

// authOf is the space-joined words of s starting with prefix.
func authOf(s, prefix string) string {
	var out []string
	for _, w := range strings.Fields(s) {
		if strings.HasPrefix(w, prefix) {
			out = append(out, strings.TrimSuffix(w, "]"))
		}
	}
	return strings.Join(out, " ")
}

// lineWith is the line of s starting with prefix.
func lineWith(s, prefix string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// With the auth service unreachable the proxy's own copy of auth.mechanisms
// decides: "SCRAM only" offers no PLAIN and no LOGIN in any protocol, and
// LOGIN and USER are refused, so no password is asked for (#2830).
func TestTheProxiesKeepTheListWhenTheServiceIsDown(t *testing.T) {
	down := func() (*authclient.Client, error) { return nil, errors.New("auth service unreachable") }
	rc := relayContext{dial: down, sessionID: "s1", mechanisms: []string{"SCRAM-SHA-256"}}

	c, r := session(t, ProtocolIMAP, rc)
	greet := readLineT(t, r)
	if strings.Contains(greet, "AUTH=PLAIN") || strings.Contains(greet, "AUTH=LOGIN") || !strings.Contains(greet, "LOGINDISABLED") {
		t.Errorf("IMAP greeting %q", greet)
	}
	c.Write([]byte("a1 LOGIN u p\r\n")) //nolint:errcheck
	if l := readLineT(t, r); !strings.Contains(l, "a1 NO [CANNOT]") {
		t.Errorf("IMAP LOGIN: %q", l)
	}

	c, r = session(t, ProtocolPOP3, rc)
	readLineT(t, r)
	c.Write([]byte("CAPA\r\n")) //nolint:errcheck
	if capa := readUntilJoined(t, r, "."); strings.Contains(capa, "PLAIN") || strings.Contains(capa, "LOGIN") || strings.Contains(capa, "\nUSER") {
		t.Errorf("POP3 CAPA:\n%s", capa)
	}
	c.Write([]byte("USER u\r\n")) //nolint:errcheck
	if l := readLineT(t, r); !strings.HasPrefix(l, "-ERR") {
		t.Errorf("POP3 USER: %q", l)
	}

	c, r = session(t, ProtocolSubmission, rc)
	readLineT(t, r)
	c.Write([]byte("EHLO client.example\r\n")) //nolint:errcheck
	if ehlo := readUntilJoined(t, r, "250 "); strings.Contains(ehlo, "PLAIN") || strings.Contains(ehlo, "LOGIN") {
		t.Errorf("submission EHLO:\n%s", ehlo)
	}

	_, r = session(t, ProtocolManageSieve, rc)
	if g := readUntilJoined(t, r, "OK"); strings.Contains(g, "PLAIN") || strings.Contains(g, "LOGIN") {
		t.Errorf("ManageSieve greeting:\n%s", g)
	}
}
