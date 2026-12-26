// Package loginproto defines the internal login-pod → backend preamble protocol.
// A login pod dials the backend and immediately sends one line before any IMAP/
// POP3/SMTP exchange starts. The backend reads the line, calls yarilo-auth VERIFY,
// and enters pre-authenticated state.
//
// Wire format: YARILO\tADDR=<ip>\tSESSION=<id>\tUSER=<user>\tTOKEN=<tok>[\tHELO=<domain>][\tPASS=<base64>][\tMUX=1]\n
// TAB-delimited, LF-terminated, no CRLF, no xtext encoding (no special characters).
// PASS, the login password base64-encoded, is sent under user_key: password
// only, on the internal mTLS channel (MAILCRYPT §14.4).
package loginproto

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/yarilomail/yarilo/v2/pkg/lineio"
)

// ErrNotYarilo is returned when the first line of a connection is not a YARILO preamble.
var ErrNotYarilo = errors.New("loginproto: not a YARILO preamble")

// Preamble carries the connection metadata sent by a login pod to a backend.
type Preamble struct {
	Addr      string // original client IP
	SessionID string // warden session identifier
	User      string // authenticated username (verified by yarilo-auth)
	Token     string // one-time session token for yarilo-auth VERIFY
	Helo      string // EHLO/HELO domain (SMTP submission only)
	// Password is the login password, under user_key: password only; the
	// backend derives the user's key from it and drops it.
	Password []byte
	// Mux offers the multiplexed backend stream (IMAP only).
	Mux bool
}

// LogValue keeps the token and the password out of every log line a
// Preamble reaches.
func (p Preamble) LogValue() slog.Value {
	return slog.GroupValue(slog.String("addr", p.Addr), slog.String("session", p.SessionID),
		slog.String("user", p.User), slog.Bool("password", len(p.Password) > 0), slog.Bool("mux", p.Mux))
}

// String is LogValue's text, for a %v that would otherwise print the fields.
func (p Preamble) String() string { return p.LogValue().String() }

// Format returns the wire-format preamble line (LF-terminated).
func (p Preamble) Format() string {
	var b strings.Builder
	b.WriteString("YARILO")
	if p.Addr != "" {
		b.WriteString("\tADDR=")
		b.WriteString(fieldValue(p.Addr))
	}
	if p.SessionID != "" {
		b.WriteString("\tSESSION=")
		b.WriteString(fieldValue(p.SessionID))
	}
	if p.User != "" {
		b.WriteString("\tUSER=")
		b.WriteString(fieldValue(p.User))
	}
	if p.Token != "" {
		b.WriteString("\tTOKEN=")
		b.WriteString(fieldValue(p.Token))
	}
	if p.Helo != "" {
		b.WriteString("\tHELO=")
		b.WriteString(fieldValue(p.Helo))
	}
	if len(p.Password) > 0 {
		b.WriteString("\tPASS=")
		b.WriteString(base64.StdEncoding.EncodeToString(p.Password))
	}
	if p.Mux {
		b.WriteString("\tMUX=1")
	}
	b.WriteByte('\n')
	return b.String()
}

// Parse reads and parses one preamble line from rd.
// Returns ErrNotYarilo if the line does not start with "YARILO".
func Parse(rd *bufio.Reader) (Preamble, error) {
	line, err := lineio.ReadLine(rd, lineio.MaxInternal)
	if err != nil {
		return Preamble{}, fmt.Errorf("loginproto: read: %w", err)
	}
	line = strings.TrimRight(line, "\n")
	return ParseLine(line)
}

// ParseLine parses a raw preamble string (without the trailing newline).
func ParseLine(line string) (Preamble, error) {
	fields := strings.Split(line, "\t")
	if len(fields) < 1 || fields[0] != "YARILO" {
		return Preamble{}, ErrNotYarilo
	}
	var p Preamble
	for _, f := range fields[1:] {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		switch k {
		case "ADDR":
			p.Addr = v
		case "SESSION":
			p.SessionID = v
		case "USER":
			p.User = v
		case "TOKEN":
			p.Token = v
		case "HELO":
			p.Helo = v
		case "PASS":
			pw, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return Preamble{}, errors.New("loginproto: PASS does not decode")
			}
			p.Password = pw
		case "MUX":
			p.Mux = v == "1"
		}
	}
	return p, nil
}

// fieldValue drops the bytes that would end a field or the line early.
func fieldValue(v string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, v)
}

// RcptTokenParam is the private RCPT parameter that carries a recipient's
// session token from lmtp-login to the backend LMTP, on a listener with
// PreambleListener.RecipientTokens only.
const RcptTokenParam = "XYARILOTOKEN"
