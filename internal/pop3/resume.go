package pop3

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// POP3 session resume (docs-internal#652): on the multiplexed stream the
// backend ends each reply with DONE, sends the listing once (SNAP) and each
// mark a command sets (MARK) before its reply line. A login pod opens the
// session on another backend from the listing and the marks.

// errResumeRefused is a snapshot this backend cannot open the session from.
var errResumeRefused = errors.New("pop3: resume refused")

// out is where a reply is written: the reply buffer on the multiplexed stream.
func (s *session) out() io.Writer {
	if s.rw != nil {
		return s.rw
	}
	return s.conn
}

// useMux puts the session on the multiplexed stream pc.
func (s *session) useMux(pc *loginproto.PreambleConn) {
	s.mux = pc
	s.end = &endWriter{conn: pc, mux: pc}
	s.rw = bufio.NewWriter(s.end)
}

// endWriter is the session's writer on the multiplexed stream: in endReply the
// last data of a reply goes out with its DONE frame in one write (#3078).
type endWriter struct {
	conn          io.Writer
	mux           *loginproto.PreambleConn
	ending, ended bool
	after         []string
}

func (e *endWriter) Write(p []byte) (int, error) {
	if !e.ending {
		return e.conn.Write(p)
	}
	e.ended = true
	if err := e.mux.WriteControl(p, append([]string{loginproto.ControlDone}, e.after...)...); err != nil {
		return 0, err
	}
	return len(p), nil
}

// endReply sends what the reply wrote and, on the multiplexed stream, the
// frame that says the reply is whole, with the frames after it in one write.
func (s *session) endReply(after ...string) {
	if s.rw == nil {
		return
	}
	s.end.after = after
	s.end.ending, s.end.ended = true, false
	err := s.rw.Flush()
	s.end.ending = false
	if err == nil && !s.end.ended {
		err = s.mux.WriteControl(nil, append([]string{loginproto.ControlDone}, after...)...)
	}
	if err != nil {
		slog.Debug("pop3: reply end not sent", "sid", s.sid, "err", err)
	}
}

// control sends a side-channel frame; a stream that broke is the login pod's
// to see.
func (s *session) control(msg string) {
	if err := s.mux.Control(msg); err != nil {
		slog.Debug("pop3: frame not sent", "sid", s.sid, "frame", msg, "err", err)
	}
}

// endSession tells the login pod that the backend ends the session itself, so
// it is not resumed.
func (s *session) endSession(reason string) {
	if s.mux != nil {
		// The idle deadline that ended the read also bounds writes.
		s.conn.SetWriteDeadline(time.Time{}) //nolint:errcheck
		s.control(loginproto.ControlEnd + " " + reason)
	}
}

// mark tells the login pod a mark this command sets, before its reply line.
func (s *session) mark(m string) {
	if s.snapOn {
		s.control(loginproto.ControlMark + " " + m)
	}
}

// announce starts the multiplexed stream after the login: RESUME-OK, and the
// listing when the login pod asked for snapshots and this is no resume.
func (s *session) announce() {
	if s.mux == nil {
		return
	}
	s.control(fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion))
	if !s.snapOn || s.resumed {
		return
	}
	uids := make([]uint32, len(s.msgs))
	for i, m := range s.msgs {
		uids[i] = m.UID
	}
	b := loginproto.NewPOP3Snapshot(s.folder.UIDValidity, uids).Encode()
	if len(b) > s.srv.opts.ResumeStateMaxSize {
		s.snapOn = false
		s.control(loginproto.ControlNoSnap + " " + loginproto.NoSnapTooLarge)
		return
	}
	enc := base64.StdEncoding.EncodeToString(b)
	part := loginproto.MaxFramePayload - len(loginproto.ControlSnapPart) - 1
	for len(enc) > part {
		s.control(loginproto.ControlSnapPart + " " + enc[:part])
		enc = enc[part:]
	}
	s.control(loginproto.ControlSnap + " " + enc)
}

// restore opens the listing and the marks of a resume snapshot in place of a
// new listing. A UID that is gone keeps its number: the session answers for
// it as for a message another session removed. A changed UIDVALIDITY, or a
// continued command whose message is not the one it was, refuses the resume.
func (s *session) restore(folder *mailbox.Folder, all []*mailbox.MessageMeta) error {
	st, err := loginproto.DecodePOP3Snapshot(s.resume)
	if err != nil {
		return fmt.Errorf("%w: %v", errResumeRefused, err)
	}
	if st.UIDValidity != folder.UIDValidity {
		return fmt.Errorf("%w: uidvalidity %d, the folder's %d", errResumeRefused, st.UIDValidity, folder.UIDValidity)
	}
	byUID := make(map[uint32]*mailbox.MessageMeta, len(all))
	for _, m := range all {
		byUID[m.UID] = m
	}
	msgs := make([]*mailbox.MessageMeta, len(st.UIDs))
	for i, uid := range st.UIDs {
		if m := byUID[uid]; m != nil {
			msgs[i] = m
		} else {
			msgs[i] = &mailbox.MessageMeta{UID: uid}
		}
	}
	if c := s.cont; c != nil {
		n, ok := contMessage(c.Command)
		if !ok || n > len(msgs) || st.UIDs[n-1] != c.UID || byUID[c.UID] == nil {
			return fmt.Errorf("%w: the reply cut at uid %d cannot go on", errResumeRefused, c.UID)
		}
	}
	s.msgs, s.deleted, s.seenMsgs, s.lastMsg = msgs, st.Deleted, st.Seen, st.Last
	return nil
}

// contMessage is the message number of a RETR or TOP command line.
func contMessage(cmd []byte) (int, bool) {
	f := strings.Fields(string(cmd))
	if len(f) < 2 || (!strings.EqualFold(f[0], "RETR") && !strings.EqualFold(f[0], "TOP")) {
		return 0, false
	}
	n, err := strconv.Atoi(f[1])
	return n, err == nil && n >= 1
}

// continueReply runs the RETR or TOP whose reply broke on the last backend,
// leaving out the bytes of the reply the client has.
func (s *session) continueReply() {
	c := s.cont
	s.cont = nil
	s.mux.SkipData(c.Skip)
	s.dispatch(strings.TrimRight(string(c.Command), "\r\n"))
	s.endReply()
}
