// Package leg is a login pod's leg to the server behind it: the start of the
// multiplexed stream, and a session opened again there from a snapshot
// (docs-internal#635 §1). The far end says it can resume with RESUME-OK; a
// far end that does not (an older backend, or a login pod behind an edge
// proxy) is a leg that never resumes.
package leg

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
)

// Start is what the far end sent before and with its greeting.
type Start struct {
	Demux *loginproto.Demux
	// Greeting is the greeting line, CRLF included.
	Greeting string
	// CanResume says the far end sent RESUME-OK with a version this build
	// reads.
	CanResume bool
	// NoSnap is a NOSNAP reason sent before the greeting: the session can not
	// be resumed from its start (user_key: password).
	NoSnap string
	// Snap is the POP3 listing a backend sends before its greeting.
	Snap []byte
}

// ReadStart reads a multiplexed stream's first frames: RESUME-OK and NOSNAP,
// then the greeting line. Any other control frame there is an error.
func ReadStart(rd *bufio.Reader, maxLine int) (*Start, error) {
	st := &Start{Demux: loginproto.NewDemux(rd)}
	line, err := st.Demux.ReadLineWith(maxLine, func(msg string) error {
		name, arg, _ := strings.Cut(msg, " ")
		switch name {
		case loginproto.ControlResumeOK:
			st.CanResume = arg == fmt.Sprint(loginproto.SnapshotVersion)
		case loginproto.ControlNoSnap:
			st.NoSnap = arg
		default:
			return fmt.Errorf("leg: control %q before the greeting", msg)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	st.Greeting = line
	return st, nil
}

// ErrRefused is a far end that would not resume the session: it answered BYE.
type ErrRefused struct{ Text string }

func (e *ErrRefused) Error() string { return "leg: resume refused: " + e.Text }

// ErrNotResumable is a far end that did not say it can resume.
var ErrNotResumable = errors.New("leg: the far end does not resume sessions")

// Resume writes the preamble that opens the session from a snapshot on conn,
// and reads the answer: the session restored (PREAUTH), or refused (BYE).
func Resume(conn net.Conn, rd *bufio.Reader, p loginproto.Preamble, maxLine int) (*Start, error) {
	if len(p.Resume) == 0 || !p.Mux || !p.Snap {
		return nil, errors.New("leg: a resume preamble needs MUX, SNAP and RESUME")
	}
	if _, err := io.WriteString(conn, p.Format()); err != nil {
		return nil, fmt.Errorf("leg: send preamble: %w", err)
	}
	b, err := rd.Peek(1)
	if err != nil {
		return nil, fmt.Errorf("leg: read start: %w", err)
	}
	if !loginproto.IsMuxed(b[0]) {
		return nil, ErrNotResumable
	}
	st, err := ReadStart(rd, maxLine)
	if err != nil {
		return nil, err
	}
	if !st.CanResume {
		return nil, ErrNotResumable
	}
	switch {
	case strings.HasPrefix(st.Greeting, "* PREAUTH"):
		return st, nil
	case strings.HasPrefix(st.Greeting, "* BYE"):
		return nil, &ErrRefused{Text: strings.TrimRight(st.Greeting, "\r\n")}
	}
	return nil, fmt.Errorf("leg: unexpected greeting %q", strings.TrimRight(st.Greeting, "\r\n"))
}

// ReadReplyStart reads the start of a stream whose far end ends each reply
// with a DONE frame (ManageSieve): RESUME-OK, then the greeting up to that
// frame. A far end that sends no RESUME-OK frames its data and nothing else:
// its greeting is read to the OK line, and the leg never resumes.
func ReadReplyStart(rd *bufio.Reader, maxLine int) (*Start, error) {
	b, err := rd.Peek(1)
	if err != nil {
		return nil, fmt.Errorf("leg: read start: %w", err)
	}
	if !loginproto.IsMuxed(b[0]) {
		return nil, errors.New("leg: the far end did not take the multiplexed stream")
	}
	st := &Start{Demux: loginproto.NewDemux(rd)}
	var greeting strings.Builder
	p := make([]byte, loginproto.MaxFramePayload)
	for done := false; !done; {
		if !st.CanResume && greeting.Len() > 0 {
			// No DONE comes: the greeting ends with its OK line.
			line, err := st.Demux.ReadLine(maxLine)
			if err != nil {
				return nil, fmt.Errorf("leg: read greeting: %w", err)
			}
			greeting.WriteString(line)
			done = replyEnd(lastLine(greeting.String()))
			continue
		}
		typ, _, msg, err := st.Demux.Next()
		if err != nil {
			return nil, fmt.Errorf("leg: read greeting: %w", err)
		}
		if typ == loginproto.FrameControl {
			name, arg, _ := strings.Cut(msg, " ")
			switch {
			case name == loginproto.ControlResumeOK && greeting.Len() == 0:
				st.CanResume = arg == fmt.Sprint(loginproto.SnapshotVersion)
			case name == loginproto.ControlDone && st.CanResume:
				done = true
			default:
				return nil, fmt.Errorf("leg: control %q in the greeting", msg)
			}
			continue
		}
		data, err := st.Demux.Data(p)
		if err != nil {
			return nil, fmt.Errorf("leg: read greeting: %w", err)
		}
		if greeting.Len()+len(data) > maxLine {
			return nil, fmt.Errorf("leg: greeting over %d bytes", maxLine)
		}
		greeting.Write(data)
		if !st.CanResume {
			done = replyEnd(lastLine(greeting.String()))
		}
	}
	st.Greeting = greeting.String()
	if last := strings.TrimSpace(lastLine(st.Greeting)); !strings.HasPrefix(last, "OK") {
		return nil, &ErrRefused{Text: last}
	}
	return st, nil
}

// lastLine is the last whole line of s, or "" when s does not end one.
func lastLine(s string) string {
	if !strings.HasSuffix(s, "\n") {
		return ""
	}
	t := strings.TrimRight(s, "\r\n")
	return t[strings.LastIndexByte(t, '\n')+1:]
}

// replyEnd says a ManageSieve line ends a reply: OK, NO or BYE.
func replyEnd(line string) bool {
	l := strings.ToUpper(strings.TrimSpace(line))
	return strings.HasPrefix(l, "OK") || strings.HasPrefix(l, "NO") || strings.HasPrefix(l, "BYE")
}

// ReadPOP3Start reads the start of a POP3 backend's multiplexed stream:
// RESUME-OK, the listing (SNAP) or NOSNAP, then the greeting line up to DONE.
// A far end that sends no RESUME-OK frames its greeting line and nothing else.
// The greeting is +OK or the backend's -ERR; the caller decides what a -ERR is.
func ReadPOP3Start(rd *bufio.Reader, maxLine int) (*Start, error) {
	b, err := rd.Peek(1)
	if err != nil {
		return nil, fmt.Errorf("leg: read start: %w", err)
	}
	if !loginproto.IsMuxed(b[0]) {
		return nil, errors.New("leg: the far end did not take the multiplexed stream")
	}
	st := &Start{Demux: loginproto.NewDemux(rd)}
	var greeting, snap strings.Builder
	p := make([]byte, loginproto.MaxFramePayload)
	for {
		if !st.CanResume && strings.HasSuffix(greeting.String(), "\n") {
			break
		}
		typ, _, msg, err := st.Demux.Next()
		if err != nil {
			return nil, fmt.Errorf("leg: read greeting: %w", err)
		}
		if typ == loginproto.FrameData {
			data, err := st.Demux.Data(p)
			if err != nil {
				return nil, fmt.Errorf("leg: read greeting: %w", err)
			}
			if greeting.Len()+len(data) > maxLine {
				return nil, fmt.Errorf("leg: greeting over %d bytes", maxLine)
			}
			greeting.Write(data)
			continue
		}
		name, arg, _ := strings.Cut(msg, " ")
		switch {
		case greeting.Len() > 0 && name != loginproto.ControlDone:
			return nil, fmt.Errorf("leg: control %q in the greeting", msg)
		case name == loginproto.ControlResumeOK:
			st.CanResume = arg == fmt.Sprint(loginproto.SnapshotVersion)
		case name == loginproto.ControlSnapPart && st.CanResume:
			snap.WriteString(arg)
		case name == loginproto.ControlSnap && st.CanResume:
			snap.WriteString(arg)
			if st.Snap, err = base64.StdEncoding.DecodeString(snap.String()); err != nil {
				return nil, fmt.Errorf("leg: listing does not decode: %w", err)
			}
		case name == loginproto.ControlNoSnap:
			st.NoSnap = arg
		case name == loginproto.ControlDone && st.CanResume && greeting.Len() > 0:
			st.Greeting = greeting.String()
			return st, nil
		default:
			return nil, fmt.Errorf("leg: control %q before the greeting", msg)
		}
	}
	st.Greeting = greeting.String()
	return st, nil
}
