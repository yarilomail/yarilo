package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-smtp"
)

// The mail trap stands in for a mail system outside the stand, for
// hack/stand/dkim-three.sh: it accepts mail for its own domain and keeps
// each message as it arrived, sends mail as an author of that domain, and
// verifies what it kept against the stand's DNS. It runs no checks.
var (
	flagTrapListen = flag.String("mailtrap-listen", "", "trap mode: address to accept SMTP on, e.g. :25; keeps each message for -mailtrap-domain in -mailtrap-dir")
	flagTrapDomain = flag.String("mailtrap-domain", "ext.test", "the domain the trap stands for")
	flagTrapDir    = flag.String("mailtrap-dir", "/var/mailtrap", "where the trap keeps messages, one file each")
	flagTrapSend   = flag.String("mailtrap-send", "", "send mode: host:port to hand one message to, as -mailtrap-from to -mailtrap-to")
	flagTrapFrom   = flag.String("mailtrap-from", "", "send mode: author and envelope sender")
	flagTrapTo     = flag.String("mailtrap-to", "", "send mode: recipient")
	flagTrapSubj   = flag.String("mailtrap-subject", "", "send mode: Subject")
	flagTrapVerify = flag.String("mailtrap-verify", "", "verify mode: a kept message's file; prints each DKIM-Signature's domain and result, the ARC set and the envelope sender")
	flagTrapDNS    = flag.String("mailtrap-dns", "stand-dns.stand-dns.svc.cluster.local:53", "verify mode: the DNS server holding the stand's keys")
	flagTrapSieve  = flag.String("mailtrap-sieve", "", "sieve mode: a script the -managesieve-user account gets as its active one, named "+trapSieveName)
	flagTrapUnset  = flag.Bool("mailtrap-sieve-remove", false, "sieve mode: remove the "+trapSieveName+" script of the -managesieve-user account")
)

// trapSieveName is the script the sieve mode puts and removes.
const trapSieveName = "mailtrap"

// trapEnvelopeHeader carries the envelope sender into the kept file: SRS
// rewrites only the envelope.
const trapEnvelopeHeader = "X-Mailtrap-Mail-From"

type trapBackend struct {
	domain, dir string
	seq         atomic.Uint64
}

func (b *trapBackend) NewSession(*smtp.Conn) (smtp.Session, error) {
	return &trapSession{b: b}, nil
}

type trapSession struct {
	b    *trapBackend
	from string
	rcpt []string
}

func (s *trapSession) AuthMechanisms() []string { return nil }

func (s *trapSession) Mail(from string, _ *smtp.MailOptions) error {
	s.from = from
	return nil
}

func (s *trapSession) Rcpt(to string, _ *smtp.RcptOptions) error {
	at := strings.LastIndexByte(to, '@')
	if at < 0 || !strings.EqualFold(to[at+1:], s.b.domain) {
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 1, 1}, Message: "not a trap address"}
	}
	s.rcpt = append(s.rcpt, strings.ToLower(to))
	return nil
}

func (s *trapSession) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	for _, to := range s.rcpt {
		name := fmt.Sprintf("%d-%04d-%s.eml", time.Now().UnixNano(), s.b.seq.Add(1), to)
		var b bytes.Buffer
		fmt.Fprintf(&b, "%s: <%s>\r\n", trapEnvelopeHeader, s.from)
		b.Write(raw)
		if err := os.WriteFile(filepath.Join(s.b.dir, name), b.Bytes(), 0o600); err != nil {
			return err
		}
		fmt.Printf("kept %s from=<%s>\n", name, s.from)
	}
	return nil
}

func (s *trapSession) Reset()        { s.from, s.rcpt = "", nil }
func (s *trapSession) Logout() error { return nil }

func runTrapListen() error {
	if err := os.MkdirAll(*flagTrapDir, 0o700); err != nil {
		return err
	}
	srv := smtp.NewServer(&trapBackend{domain: strings.ToLower(*flagTrapDomain), dir: *flagTrapDir})
	srv.Addr = *flagTrapListen
	srv.Domain = "mx." + *flagTrapDomain
	srv.ReadTimeout, srv.WriteTimeout = time.Minute, time.Minute
	srv.MaxMessageBytes = 10 << 20
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); _ = srv.Close() }()
	fmt.Printf("mailtrap: accepting mail for %s on %s\n", *flagTrapDomain, *flagTrapListen)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, smtp.ErrServerClosed) {
		return err
	}
	return nil
}

// trapMessage is the message the send mode hands over: plain, no signature,
// as a mail system without DKIM would send it.
func trapMessage(from, to, subject string, now time.Time) []byte {
	host := from[strings.LastIndexByte(from, '@')+1:]
	return []byte(fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%d.mailtrap@%s>\r\n\r\nA message from the stand's mail trap.\r\n",
		from, to, subject, now.UTC().Format(time.RFC1123Z), now.UnixNano(), host))
}

func runTrapSend() error {
	if *flagTrapFrom == "" || *flagTrapTo == "" {
		return errors.New("-mailtrap-from and -mailtrap-to are required")
	}
	c, err := smtp.Dial(*flagTrapSend)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := c.Hello("mx." + *flagTrapDomain); err != nil {
		return err
	}
	if err := c.SendMail(*flagTrapFrom, []string{*flagTrapTo}, bytes.NewReader(trapMessage(*flagTrapFrom, *flagTrapTo, *flagTrapSubj, time.Now()))); err != nil {
		return err
	}
	fmt.Printf("sent from=<%s> to=<%s> subject=%q\n", *flagTrapFrom, *flagTrapTo, *flagTrapSubj)
	return c.Quit()
}

// trapResolver asks the stand's DNS only, so a key is the stand's or none.
func trapResolver(server string) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, server)
	}}
}

// trapReport is what verify mode prints: the envelope sender, every
// signature with its result, and every ARC field by instance.
func trapReport(raw []byte, lookup func(string) ([]string, error)) (string, error) {
	var out strings.Builder
	envFrom, arc := "", map[string][]string{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch n := strings.ToLower(strings.TrimSpace(name)); n {
		case strings.ToLower(trapEnvelopeHeader):
			envFrom = strings.TrimSpace(value)
		case "arc-seal", "arc-message-signature", "arc-authentication-results":
			inst := "?"
			if i := strings.Index(value, "i="); i >= 0 {
				inst = strings.TrimSpace(strings.SplitN(value[i+2:], ";", 2)[0])
			}
			arc[inst] = append(arc[inst], n)
		}
	}
	fmt.Fprintf(&out, "envelope from: %s\n", envFrom)
	vs, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{LookupTXT: lookup})
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&out, "dkim signatures: %d\n", len(vs))
	for _, v := range vs {
		res := "valid"
		if v.Err != nil {
			res = "invalid: " + v.Err.Error()
		}
		fmt.Fprintf(&out, "  d=%s: %s\n", v.Domain, res)
	}
	insts := make([]string, 0, len(arc))
	for i := range arc {
		insts = append(insts, i)
	}
	sort.Strings(insts)
	fmt.Fprintf(&out, "arc sets: %d\n", len(insts))
	for _, i := range insts {
		sort.Strings(arc[i])
		fmt.Fprintf(&out, "  i=%s: %s\n", i, strings.Join(arc[i], ", "))
	}
	return out.String(), nil
}

func runTrapVerify() error {
	raw, err := os.ReadFile(*flagTrapVerify)
	if err != nil {
		return err
	}
	r := trapResolver(*flagTrapDNS)
	report, err := trapReport(raw, func(name string) ([]string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return r.LookupTXT(ctx, name)
	})
	if err != nil {
		return err
	}
	fmt.Print(report)
	return nil
}

// runMailtrap runs the mode a mailtrap flag asks for; false when none does.
func runMailtrap() (bool, error) {
	switch {
	case *flagTrapListen != "":
		return true, runTrapListen()
	case *flagTrapSend != "":
		return true, runTrapSend()
	case *flagTrapVerify != "":
		return true, runTrapVerify()
	case *flagTrapSieve != "":
		return true, putAndActivateSieve(trapSieveName, strings.ReplaceAll(*flagTrapSieve, "\\n", "\r\n"))
	case *flagTrapUnset:
		msieveDeactivateAndDelete(trapSieveName)
		return true, nil
	}
	return false, nil
}
