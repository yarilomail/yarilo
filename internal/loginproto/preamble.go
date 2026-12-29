// Package loginproto defines the internal login-pod → backend preamble protocol.
// A login pod dials the backend and immediately sends one line before any IMAP/
// POP3/SMTP exchange starts. The backend reads the line, calls yarilo-auth VERIFY,
// and enters pre-authenticated state.
//
// Wire format: YARILO\tADDR=<ip>\tSESSION=<id>\tUSER=<user>\tTOKEN=<tok>[\tHELO=<domain>][\tPASS=<base64>][\tMUX=1][\tSNAP=1][\tRESUME=<base64>][\tCONT=<uid>:<skip>:<base64>]\n
// TAB-delimited, LF-terminated, no CRLF, no xtext encoding (no special characters).
// PASS, the login password base64-encoded, is sent under user_key: password
// only, on the internal mTLS channel (MAILCRYPT §14.4). SNAP asks an IMAP
// backend for snapshots of the session; RESUME opens the session from one,
// and CONT continues a FETCH whose reply broke (docs-internal#635).
package loginproto

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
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
	// Mux offers the multiplexed backend stream (IMAP; POP3 and ManageSieve to resume).
	Mux bool
	// Snap asks for session snapshots on the multiplexed stream, so the
	// session can be resumed on another backend (IMAP and POP3).
	Snap bool
	// Resume is an encoded Snapshot (POP3Snapshot on POP3): the backend opens
	// the session from it instead of a new one.
	Resume []byte
	// Cont continues a FETCH, or a POP3 RETR or TOP, whose reply broke on the
	// last backend; with Resume only.
	Cont *FetchCont
}

// FetchCont is a FETCH to run again from the message whose reply broke: the
// messages before UID are skipped, and the first Skip bytes of that message's
// reply, which the client already has, are not sent again.
type FetchCont struct {
	UID     uint32
	Skip    int64
	Command []byte // the command line as the client sent it, CRLF included
}

func (c *FetchCont) format() string {
	return fmt.Sprintf("%d:%d:%s", c.UID, c.Skip, base64.StdEncoding.EncodeToString(c.Command))
}

func parseFetchCont(v string) (*FetchCont, error) {
	parts := strings.SplitN(v, ":", 3)
	if len(parts) != 3 {
		return nil, errors.New("loginproto: CONT has no three parts")
	}
	uid, err := strconv.ParseUint(parts[0], 10, 32)
	if err != nil || uid == 0 {
		return nil, errors.New("loginproto: CONT uid")
	}
	skip, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || skip < 0 {
		return nil, errors.New("loginproto: CONT skip")
	}
	cmd, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(cmd) == 0 {
		return nil, errors.New("loginproto: CONT command")
	}
	return &FetchCont{UID: uint32(uid), Skip: skip, Command: cmd}, nil
}

// LogValue keeps the token and the password out of every log line a
// Preamble reaches.
func (p Preamble) LogValue() slog.Value {
	return slog.GroupValue(slog.String("addr", p.Addr), slog.String("session", p.SessionID),
		slog.String("user", p.User), slog.Bool("password", len(p.Password) > 0), slog.Bool("mux", p.Mux),
		slog.Bool("snap", p.Snap), slog.Int("resume", len(p.Resume)), slog.Bool("cont", p.Cont != nil))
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
	if p.Snap {
		b.WriteString("\tSNAP=1")
	}
	if len(p.Resume) > 0 {
		b.WriteString("\tRESUME=")
		b.WriteString(base64.StdEncoding.EncodeToString(p.Resume))
	}
	if p.Cont != nil {
		b.WriteString("\tCONT=")
		b.WriteString(p.Cont.format())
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
		case "SNAP":
			p.Snap = v == "1"
		case "RESUME":
			st, err := base64.StdEncoding.DecodeString(v)
			if err != nil || len(st) == 0 {
				return Preamble{}, errors.New("loginproto: RESUME does not decode")
			}
			p.Resume = st
		case "CONT":
			c, err := parseFetchCont(v)
			if err != nil {
				return Preamble{}, err
			}
			p.Cont = c
		}
	}
	if p.Cont != nil && len(p.Resume) == 0 {
		return Preamble{}, errors.New("loginproto: CONT without RESUME")
	}
	if (p.Snap || len(p.Resume) > 0) && !p.Mux {
		return Preamble{}, errors.New("loginproto: SNAP or RESUME without MUX")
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
