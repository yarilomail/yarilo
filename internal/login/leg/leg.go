// Package leg is a login pod's leg to the server behind it: the start of the
// multiplexed stream, and a session opened again there from a snapshot
// (docs-internal#635 §1). The far end says it can resume with RESUME-OK; a
// far end that does not (an older backend, or a login pod behind an edge
// proxy) is a leg that never resumes.
package leg

import (
	"bufio"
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
