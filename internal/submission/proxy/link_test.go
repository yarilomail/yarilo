package proxy

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	goSmtp "github.com/emersion/go-smtp"

	"github.com/yarilomail/yarilo/v2/internal/submission/proxy/relaytest"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// bigBody is larger than the socket buffers, so a relay that closes mid-DATA
// makes a write fail before the end of DATA goes out.
var bigBody = "Subject: x\r\n\r\n" + strings.Repeat(strings.Repeat("x", 998)+"\r\n", 16<<10)

func relayCfg(r *relaytest.Relay) config.RelayConfig {
	return config.RelayConfig{Host: r.Host, Port: r.Port, SSL: "no", ConnectTimeout: 5, CommandTimeout: 5}
}

// Send marks a broken link with its stage, and only a break after the end of
// DATA as one that may have sent; each still unwraps to 451 4.4.0 (#2998).
func TestSendMarksABrokenLinkAndItsStage(t *testing.T) {
	cases := []struct {
		stage      string
		body       string
		wantStages []string
		wantMay    bool
	}{
		{relaytest.BeforeMail, "Subject: x\r\n\r\nx\r\n", []string{"MAIL"}, false},
		{relaytest.AfterRcpt, "Subject: x\r\n\r\nx\r\n", []string{"DATA"}, false},
		{relaytest.MidData, bigBody, []string{"DATA", "end of DATA"}, false},
		{relaytest.AfterFinalDot, "Subject: x\r\n\r\nx\r\n", []string{"end of DATA"}, true},
	}
	for _, c := range cases {
		t.Run(c.stage, func(t *testing.T) {
			r := relaytest.Start(t, c.stage)
			err := New(relayCfg(r), "mx.test").Send("u@d.test", []string{"x@e.test"}, strings.NewReader(c.body), nil, "u@d.test", "sid1")
			var link *LinkError
			if !errors.As(err, &link) {
				t.Fatalf("Send = %v, want a *LinkError", err)
			}
			if !contains(c.wantStages, link.Stage()) || link.MayHaveSent() != c.wantMay {
				t.Errorf("stage %q may-have-sent %v, want one of %v and %v", link.Stage(), link.MayHaveSent(), c.wantStages, c.wantMay)
			}
			var se *goSmtp.SMTPError
			if !errors.As(err, &se) || se.Code != 451 || se.EnhancedCode != (goSmtp.EnhancedCode{4, 4, 0}) {
				t.Errorf("reply = %v, want 451 4.4.0", se)
			}
		})
	}
	r := relaytest.Start(t, relaytest.None)
	if err := New(relayCfg(r), "mx.test").Send("u@d.test", []string{"x@e.test"}, strings.NewReader("Subject: x\r\n\r\nx\r\n"), nil, "u@d.test", "sid1"); err != nil || r.Queued() != 1 {
		t.Errorf("a kept link: err %v, queued %d", err, r.Queued())
	}
}

// An SMTP client still gets a plain 451 4.4.0 for the same breaks: go-smtp's
// server reads the reply by a type assertion.
func TestTheTransactionStillAnswers451(t *testing.T) {
	for _, stage := range []string{relaytest.MidData, relaytest.AfterFinalDot} {
		t.Run(stage, func(t *testing.T) {
			r := relaytest.Start(t, stage)
			tx, err := New(relayCfg(r), "mx.test").Begin("u@d.test", nil, "u@d.test", "sid1")
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Rcpt("x@e.test"); err != nil {
				t.Fatal(err)
			}
			body := "Subject: x\r\n\r\nx\r\n"
			if stage == relaytest.MidData {
				body = bigBody
			}
			err = tx.Data(strings.NewReader(body))
			se, ok := err.(*goSmtp.SMTPError) //nolint:errorlint // the server's own check
			if !ok || se.Code != 451 || se.EnhancedCode != (goSmtp.EnhancedCode{4, 4, 0}) {
				t.Errorf("Data = %#v, want a plain *SMTPError 451 4.4.0", err)
			}
		})
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// failDot is a link whose write of the end of DATA fails, as when the relay
// went away while the last bytes were on their way.
type failDot struct{ net.Conn }

func (f failDot) Write(b []byte) (int, error) {
	if bytes.HasSuffix(b, []byte("\r\n.\r\n")) {
		return 0, errors.New("write: broken pipe")
	}
	return f.Conn.Write(b)
}

// A failed write of the end of DATA is a break before the body went: only a
// missing reply after every write may have sent (#2998). Through go-smtp's
// own client, on a link that fails that one write.
func TestAFailedWriteOfTheEndOfDATAHasNotSent(t *testing.T) {
	client, relay := net.Pipe()
	r := &relaytest.Relay{}
	go r.Serve(relay, relaytest.None)
	t.Cleanup(func() { client.Close(); relay.Close() })
	w := &watchConn{Conn: failDot{client}}
	c := goSmtp.NewClient(w)
	if err := c.Hello("mx.test"); err != nil {
		t.Fatal(err)
	}
	err := send(c, w, "u@d.test", []string{"x@e.test"}, strings.NewReader("Subject: x\r\n\r\nx\r\n"))
	var link *LinkError
	if !errors.As(err, &link) || link.Stage() != "end of DATA" || link.MayHaveSent() {
		t.Errorf("send = %v (%+v), want a break at the end of DATA that has not sent", err, link)
	}
}

type utf8Seen struct {
	mu   sync.Mutex
	utf8 []bool
}

type utf8Relay struct{ seen *utf8Seen }

func (b utf8Relay) NewSession(*goSmtp.Conn) (goSmtp.Session, error) { return utf8Session(b), nil }

type utf8Session struct{ seen *utf8Seen }

func (s utf8Session) Mail(_ string, o *goSmtp.MailOptions) error {
	s.seen.mu.Lock()
	defer s.seen.mu.Unlock()
	s.seen.utf8 = append(s.seen.utf8, o != nil && o.UTF8)
	return nil
}
func (s utf8Session) Rcpt(string, *goSmtp.RcptOptions) error { return nil }
func (s utf8Session) Data(r io.Reader) error                 { _, _ = io.ReadAll(r); return nil }
func (s utf8Session) Reset()                                 {}
func (s utf8Session) Logout() error                          { return nil }

// Send asks for SMTPUTF8 when an address is not ASCII, as SendMail did.
func TestSendAsksForSMTPUTF8OnlyForANonASCIIAddress(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := &utf8Seen{}
	srv := goSmtp.NewServer(utf8Relay{seen})
	srv.Domain = "relay.test"
	srv.EnableSMTPUTF8 = true
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { srv.Close() })
	addr := ln.Addr().(*net.TCPAddr)
	cfg := config.RelayConfig{Host: addr.IP.String(), Port: addr.Port, SSL: "no", ConnectTimeout: 5, CommandTimeout: 5}
	for _, rcpt := range []string{"x@e.test", "жук@e.test"} {
		if err := New(cfg, "mx.test").Send("u@d.test", []string{rcpt}, strings.NewReader("Subject: x\r\n\r\nx\r\n"), nil, "u@d.test", "sid1"); err != nil {
			t.Fatalf("Send to %s: %v", rcpt, err)
		}
	}
	seen.mu.Lock()
	defer seen.mu.Unlock()
	if len(seen.utf8) != 2 || seen.utf8[0] || !seen.utf8[1] {
		t.Errorf("SMTPUTF8 per send = %v, want [false true]", seen.utf8)
	}
}

// What go-smtp's client refuses before a write is final, not a broken link:
// a non-ASCII address with a relay without SMTPUTF8 (relaytest offers none),
// and an address with CR or LF (#3001).
func TestSendRefusesWhatTheClientCannotSend(t *testing.T) {
	cases := []struct {
		name     string
		from     string
		rcpt     string
		wantCode int
		wantEnh  goSmtp.EnhancedCode
	}{
		{"a non-ASCII recipient", "u@d.test", "жук@e.test", 553, goSmtp.EnhancedCode{5, 6, 7}},
		{"a non-ASCII sender", "жук@d.test", "x@e.test", 553, goSmtp.EnhancedCode{5, 6, 7}},
		{"CR in the sender", "u\r@d.test", "x@e.test", 501, goSmtp.EnhancedCode{5, 1, 3}},
		{"LF in a recipient", "u@d.test", "x\n@e.test", 501, goSmtp.EnhancedCode{5, 1, 3}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := relaytest.Start(t, relaytest.None)
			err := New(relayCfg(r), "mx.test").Send(c.from, []string{c.rcpt}, strings.NewReader("Subject: x\r\n\r\nx\r\n"), nil, "u@d.test", "sid1")
			var link *LinkError
			if errors.As(err, &link) {
				t.Fatalf("Send = %v, a broken link; want a final refusal", err)
			}
			se, ok := err.(*goSmtp.SMTPError) //nolint:errorlint // the reply as it is
			if !ok || se.Code != c.wantCode || se.EnhancedCode != c.wantEnh {
				t.Errorf("Send = %#v, want %d %v", err, c.wantCode, c.wantEnh)
			}
			if r.Queued() != 0 {
				t.Errorf("queued %d, want 0", r.Queued())
			}
		})
	}
}
