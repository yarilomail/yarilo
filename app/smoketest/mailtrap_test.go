package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/emersion/go-smtp"
)

// signed returns msg with a DKIM-Signature of d=domain, and the TXT record
// that verifies it.
func signed(t *testing.T, domain string, msg []byte) ([]byte, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dkim.Sign(&out, bytes.NewReader(msg), &dkim.SignOptions{Domain: domain, Selector: "s1", Signer: priv}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), "v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)
}

// The report names the envelope sender, says whether each signature
// verifies against the given DNS, and lists the ARC set by instance.
func TestTheTrapReportVerifiesEachSignature(t *testing.T) {
	msg := trapMessage("u2@d00001.test", "x@ext.test", "away", time.Unix(1_800_000_000, 0))
	sig, txt := signed(t, "d00001.test", msg)
	lookup := func(name string) ([]string, error) {
		if name == "s1._domainkey.d00001.test" {
			return []string{txt}, nil
		}
		return nil, errors.New("no such record")
	}
	kept := append([]byte(trapEnvelopeHeader+": <>\r\n"), sig...)

	got, err := trapReport(kept, lookup)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"envelope from: <>", "dkim signatures: 1", "d=d00001.test: valid", "arc sets: 0"} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}

	tampered := bytes.Replace(kept, []byte("A message from"), []byte("A message frum"), 1)
	if got, err = trapReport(tampered, lookup); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "d=d00001.test: invalid") {
		t.Errorf("a changed body verified:\n%s", got)
	}

	arc := append([]byte(trapEnvelopeHeader+": <SRS0=ab=cd=ext.test=x@fwd.d00001.test>\r\n"+
		"ARC-Seal: i=1; a=rsa-sha256; cv=none; d=fwd.d00001.test; s=arc; b=x\r\n"+
		"ARC-Message-Signature: i=1; a=rsa-sha256; d=fwd.d00001.test; s=arc; b=x\r\n"+
		"ARC-Authentication-Results: i=1; mx.d00001.test; none\r\n"), msg...)
	if got, err = trapReport(arc, lookup); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"envelope from: <SRS0=", "dkim signatures: 0", "arc sets: 1",
		"i=1: arc-authentication-results, arc-message-signature, arc-seal"} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
}

// The trap takes mail only for its own domain and keeps it whole, the
// envelope sender in front.
func TestTheTrapKeepsItsOwnDomainOnly(t *testing.T) {
	dir := t.TempDir()
	s := &trapSession{b: &trapBackend{domain: "ext.test", dir: dir}}
	if err := s.Mail("SRS0=ab=cd=ext.test=x@fwd.d00001.test", nil); err != nil {
		t.Fatal(err)
	}
	var serr *smtp.SMTPError
	if err := s.Rcpt("u1@d00001.test", nil); !errors.As(err, &serr) || serr.Code != 550 {
		t.Errorf("a stand address was taken: %v", err)
	}
	if err := s.Rcpt("X@Ext.Test", nil); err != nil {
		t.Fatal(err)
	}
	msg := trapMessage("tester@ext.test", "x@ext.test", "hi", time.Unix(1_800_000_000, 0))
	if err := s.Data(bytes.NewReader(msg)); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*-x@ext.test.eml"))
	if err != nil || len(files) != 1 {
		t.Fatalf("kept files = %v, %v; want one", files, err)
	}
	got, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	want := trapEnvelopeHeader + ": <SRS0=ab=cd=ext.test=x@fwd.d00001.test>\r\n" + string(msg)
	if string(got) != want {
		t.Errorf("kept\n%q\nwant\n%q", got, want)
	}
}
