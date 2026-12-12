package loginproto

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// A password of any bytes, a tab, a newline and invalid UTF-8 among them,
// crosses the preamble unchanged and ends nothing early (MAILCRYPT §14.4).
func TestThePasswordCrossesThePreambleIntact(t *testing.T) {
	pw := []byte("p\tass\nwo\rrd \xff\x00 ü")
	line := Preamble{User: "u@x", Token: "t", Password: pw}.Format()
	if strings.Count(line, "\n") != 1 || strings.Contains(line, string(pw)) {
		t.Fatalf("the line carries the password in clear or ends early: %q", line)
	}
	got, err := Parse(bufio.NewReader(strings.NewReader(line)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Password, pw) || got.User != "u@x" || got.Token != "t" {
		t.Fatalf("parsed %+v", got)
	}
	if _, err := ParseLine("YARILO\tUSER=u\tPASS=***"); err == nil || strings.Contains(err.Error(), "***") {
		t.Fatalf("a PASS that does not decode: %v", err)
	}
}

// Neither a log line nor a %v of the preamble shows the password or the token.
func TestThePreambleKeepsItsSecretsOutOfLogs(t *testing.T) {
	p := Preamble{User: "u@x", Token: "the-token", Password: []byte("the-password")}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "preamble", p)
	for _, s := range []string{buf.String(), fmt.Sprint(p), fmt.Sprintf("%+v", p), fmt.Sprintf("%v", &p)} {
		if strings.Contains(s, "the-password") || strings.Contains(s, "the-token") ||
			strings.Contains(s, fmt.Sprint(p.Password)) || strings.Contains(s, base64.StdEncoding.EncodeToString(p.Password)) {
			t.Fatalf("a secret reaches the text: %s", s)
		}
	}
}

// The session takes the password once; the connection keeps no copy.
func TestThePasswordIsTakenOnce(t *testing.T) {
	c := &PreambleConn{password: []byte("pw")}
	if got := c.TakePassword(); string(got) != "pw" {
		t.Fatalf("first take %q", got)
	}
	if got := c.TakePassword(); got != nil {
		t.Fatalf("second take %q", got)
	}
}
