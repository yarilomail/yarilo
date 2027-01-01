package pop3

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// fixedUVIndex is mockIndex with one UIDVALIDITY, as a folder on disk has.
type fixedUVIndex struct {
	*mockIndex
	uv uint32
}

func (f *fixedUVIndex) OpenUser(_ *mailbox.UserInfo) mailbox.UserIndex { return f }
func (f *fixedUVIndex) OpenFolder(folder string, _ uint32) (*mailbox.Folder, error) {
	return &mailbox.Folder{ID: 1, Name: folder, UIDValidity: f.uv}, nil
}

// muxStore is three messages of one user, as the pods of a tag share them.
type muxStore struct {
	t      *testing.T
	home   string
	bodies map[string][]byte
	idx    *fixedUVIndex
	opts   Options
}

func newMuxStore(t *testing.T, uids ...uint32) *muxStore {
	st := &muxStore{t: t, home: t.TempDir(), bodies: map[string][]byte{}}
	var msgs []*mailbox.MessageMeta
	for _, uid := range uids {
		body := fmt.Sprintf("Subject: m%d\r\n\r\nbody %d\r\n", uid, uid)
		st.bodies[strconv.Itoa(int(uid))] = []byte(body)
		msgs = append(msgs, &mailbox.MessageMeta{UID: uid, Size: uint32(len(body))})
	}
	st.idx = &fixedUVIndex{mockIndex: &mockIndex{msgs: msgs}, uv: 1700}
	st.opts = newTestOpts(t, &mockAuth{}, &mockMailbox{bodies: st.bodies}, st.idx)
	st.opts.ResumeStateMaxSize = 64 << 10
	return st
}

// leg is a login pod's view of one backend session on the multiplexed stream.
type leg struct {
	t      *testing.T
	c      net.Conn
	demux  *loginproto.Demux
	writes *writesConn
	// done is closed when the backend session has ended.
	done chan struct{}
}

// writesConn keeps each write of the backend, so a test sees what one write
// carried.
type writesConn struct {
	net.Conn
	mu     sync.Mutex
	writes [][]byte
}

func (w *writesConn) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes = append(w.writes, append([]byte(nil), p...))
	w.mu.Unlock()
	return w.Conn.Write(p)
}

// open starts a backend session for pc as a login pod would hand it over.
func (st *muxStore) open(wrap func(net.Conn) *loginproto.PreambleConn) *leg {
	c, pipe := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	c.SetDeadline(deadline)    //nolint:errcheck
	pipe.SetDeadline(deadline) //nolint:errcheck
	s := &writesConn{Conn: pipe}
	done := make(chan struct{})
	go func() {
		defer close(done)
		New(st.opts).newSession(wrap(s)).serve()
	}()
	st.t.Cleanup(func() {
		c.Close() //nolint:errcheck
		<-done
	})
	return &leg{t: st.t, c: c, demux: loginproto.NewDemux(bufio.NewReader(c)), writes: s, done: done}
}

func (st *muxStore) snapLeg() *leg {
	return st.open(func(c net.Conn) *loginproto.PreambleConn {
		return loginproto.NewResumePreambleConn(c, "u@x", st.home, "sid-1", nil, nil)
	})
}

func (st *muxStore) resumeLeg(snap *loginproto.POP3Snapshot, cont *loginproto.FetchCont) *leg {
	return st.open(func(c net.Conn) *loginproto.PreambleConn {
		return loginproto.NewResumePreambleConn(c, "u@x", st.home, "sid-1", snap.Encode(), cont)
	})
}

// reply reads one reply up to its DONE: its data and its frames, a frame that
// came after data marked "after:".
func (l *leg) reply() (string, []string) {
	l.t.Helper()
	var data strings.Builder
	var frames []string
	p := make([]byte, loginproto.MaxFramePayload)
	for {
		typ, _, msg, err := l.demux.Next()
		if err != nil {
			l.t.Fatalf("read after %q %q: %v", data.String(), frames, err)
		}
		if typ == loginproto.FrameControl {
			if msg == loginproto.ControlDone {
				return data.String(), frames
			}
			if data.Len() > 0 {
				msg = "after:" + msg
			}
			frames = append(frames, msg)
			continue
		}
		b, err := l.demux.Data(p)
		if err != nil {
			l.t.Fatal(err)
		}
		data.Write(b)
	}
}

func (l *leg) send(line string) {
	l.t.Helper()
	if _, err := l.c.Write([]byte(line + "\r\n")); err != nil {
		l.t.Fatal(err)
	}
}

// snapOf decodes the listing of SNAP frames.
func snapOf(t *testing.T, frames []string) *loginproto.POP3Snapshot {
	t.Helper()
	var enc strings.Builder
	for _, f := range frames {
		name, arg, _ := strings.Cut(f, " ")
		if name == loginproto.ControlSnapPart || name == loginproto.ControlSnap {
			enc.WriteString(arg)
		}
	}
	b, err := base64.StdEncoding.DecodeString(enc.String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := loginproto.DecodePOP3Snapshot(b)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The first reply of a session that sends snapshots: RESUME-OK and the
// listing come before the greeting, which ends with DONE.
func TestAPOP3SessionStartsWithItsListing(t *testing.T) {
	st := newMuxStore(t, 4, 5, 9)
	l := st.snapLeg()
	data, frames := l.reply()
	if !strings.HasPrefix(data, "+OK") || len(frames) < 2 || frames[0] != loginproto.ControlResumeOK+" 1" {
		t.Fatalf("greeting %q frames %q", data, frames)
	}
	s := snapOf(t, frames)
	if s.UIDValidity != 1700 || fmt.Sprint(s.UIDs) != "[4 5 9]" {
		t.Fatalf("listing %+v", s)
	}
}

// Each command that sets a mark says it before its reply line, and only then.
func TestEachMarkComesBeforeItsReply(t *testing.T) {
	for _, tc := range []struct {
		cmd    string
		last   bool
		frames string
	}{
		{"DELE 2", false, "[MARK del 2]"},
		{"RETR 3", false, "[MARK seen 3 MARK last 3]"},
		{"TOP 3 0", false, "[]"},
		{"STAT", false, "[]"},
		{"RSET", false, "[MARK rset]"},
		{"RSET", true, "[MARK rset MARK last 0]"},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			st := newMuxStore(t, 1, 2, 3)
			st.opts.EnableLast = tc.last
			l := st.snapLeg()
			l.reply()
			l.send(tc.cmd)
			data, frames := l.reply()
			if !strings.HasPrefix(data, "+OK") || fmt.Sprint(frames) != tc.frames {
				t.Fatalf("reply %q frames %q, want %s", data, frames, tc.frames)
			}
		})
	}
}

// A second RETR of a read message sends no mark: the login pod has it.
func TestASecondReadSendsNoMark(t *testing.T) {
	st := newMuxStore(t, 1, 2)
	l := st.snapLeg()
	l.reply()
	l.send("RETR 1")
	l.reply()
	l.send("RETR 1")
	if _, frames := l.reply(); len(frames) != 0 {
		t.Fatalf("frames %q", frames)
	}
}

// A listing over pop3_resume_state_max_size says NOSNAP too_large, and the
// session goes on without marks.
func TestAListingOverTheBoundIsNotSent(t *testing.T) {
	st := newMuxStore(t, 1, 2, 3)
	st.opts.ResumeStateMaxSize = 4
	l := st.snapLeg()
	data, frames := l.reply()
	if !strings.HasPrefix(data, "+OK") || fmt.Sprint(frames) != "[RESUME-OK 1 NOSNAP too_large]" {
		t.Fatalf("greeting %q frames %q", data, frames)
	}
	l.send("DELE 1")
	if data, frames := l.reply(); !strings.HasPrefix(data, "+OK") || len(frames) != 0 {
		t.Fatalf("DELE %q frames %q", data, frames)
	}
}

// A resumed session has the listing and the marks of its snapshot: LIST
// leaves out the deleted message, LAST answers as before, and QUIT removes
// the deleted one; a UID gone from the folder keeps its number.
func TestAResumedSessionHasItsListingAndMarks(t *testing.T) {
	st := newMuxStore(t, 1, 2, 3)
	st.opts.EnableLast = true
	snap := loginproto.NewPOP3Snapshot(1700, []uint32{1, 2, 3, 7})
	for _, m := range []string{"del 2", "seen 3", "last 3"} {
		if err := snap.Apply(m); err != nil {
			t.Fatal(err)
		}
	}
	l := st.resumeLeg(snap, nil)
	if data, frames := l.reply(); !strings.HasPrefix(data, "+OK") || fmt.Sprint(frames) != "[RESUME-OK 1]" {
		t.Fatalf("greeting %q frames %q", data, frames)
	}
	for _, tc := range []struct{ cmd, want string }{
		{"LIST", "1 "},
		{"LAST", "+OK 3\r\n"},
		{"RETR 4", "-ERR unable to fetch message\r\n"},
		{"DELE 2", "-ERR message deleted\r\n"},
	} {
		l.send(tc.cmd)
		data, _ := l.reply()
		switch tc.cmd {
		case "LIST":
			if strings.Contains(data, "\r\n2 ") || !strings.Contains(data, "\r\n3 ") || !strings.Contains(data, "\r\n4 0\r\n") {
				t.Errorf("LIST %q: want 1, 3 and the gone 4, not 2", data)
			}
		default:
			if data != tc.want {
				t.Errorf("%s: %q, want %q", tc.cmd, data, tc.want)
			}
		}
	}
	l.send("QUIT")
	if data, _ := l.reply(); !strings.HasPrefix(data, "+OK") {
		t.Fatalf("QUIT %q", data)
	}
	if fmt.Sprint(st.idx.expunged) != "[2]" {
		t.Fatalf("expunged %v, want [2]", st.idx.expunged)
	}
}

// A resume is refused when the folder's UIDVALIDITY changed, or when the
// reply it goes on with is of another message or one that is gone.
func TestAResumeTheFolderCannotHoldIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		uv   uint32
		cont *loginproto.FetchCont
	}{
		{"uidvalidity changed", 1701, nil},
		{"cut reply of another message", 1700, &loginproto.FetchCont{UID: 2, Skip: 5, Command: []byte("RETR 1\r\n")}},
		{"cut reply of a message that is gone", 1700, &loginproto.FetchCont{UID: 7, Skip: 5, Command: []byte("RETR 4\r\n")}},
		{"cut reply of no message", 1700, &loginproto.FetchCont{UID: 1, Skip: 5, Command: []byte("STAT\r\n")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newMuxStore(t, 1, 2, 3)
			l := st.resumeLeg(loginproto.NewPOP3Snapshot(tc.uv, []uint32{1, 2, 3, 7}), tc.cont)
			if data, _ := l.reply(); !strings.HasPrefix(data, "-ERR [SYS/TEMP]") {
				t.Fatalf("greeting %q, want -ERR [SYS/TEMP]", data)
			}
		})
	}
}

// A RETR cut in its reply goes on from where the client is: the new backend
// leaves out the bytes the client has, and the two parts make one reply.
func TestACutReadGoesOnFromTheClientsOffset(t *testing.T) {
	for _, cmd := range []string{"RETR 2", "TOP 2 0"} {
		t.Run(cmd, func(t *testing.T) {
			st := newMuxStore(t, 1, 2, 3)
			whole := st.snapLeg()
			whole.reply()
			whole.send(cmd)
			full, _ := whole.reply()
			for _, skip := range []int{1, 9, len(full) - 3} {
				cont := &loginproto.FetchCont{UID: 2, Skip: int64(skip), Command: []byte(cmd + "\r\n")}
				l := st.resumeLeg(loginproto.NewPOP3Snapshot(1700, []uint32{1, 2, 3}), cont)
				if data, _ := l.reply(); !strings.HasPrefix(data, "+OK") {
					t.Fatalf("greeting %q", data)
				}
				if rest, _ := l.reply(); full[:skip]+rest != full {
					t.Errorf("skip %d: rest %q, want %q", skip, rest, full[skip:])
				}
			}
		})
	}
}

// With pop3_lock_session, a resume takes over the lock its own session left;
// a lock of another live session refuses it, as a login is refused.
func TestAResumeTakesOverItsOwnSessionLock(t *testing.T) {
	for _, tc := range []struct {
		name, owner, want string
	}{
		{"its own", "123 sid-1\n", "+OK"},
		{"another session's", "123 sid-2\n", "-ERR [IN-USE]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newMuxStore(t, 1)
			st.opts.LockSession = true
			path := filepath.Join(st.home, "yarilo-pop3-session.lock")
			if err := os.WriteFile(path, []byte(tc.owner), 0o600); err != nil {
				t.Fatal(err)
			}
			l := st.resumeLeg(loginproto.NewPOP3Snapshot(1700, []uint32{1}), nil)
			if data, _ := l.reply(); !strings.HasPrefix(data, tc.want) {
				t.Fatalf("greeting %q, want %s", data, tc.want)
			}
			b, _ := os.ReadFile(path)
			if f := strings.Fields(string(b)); tc.want == "+OK" && (len(f) != 3 || f[1] != "sid-1") {
				t.Fatalf("lock %q, want this session's", b)
			}
		})
	}
}

// The last line of each reply and its DONE go out in one write: a backend that
// ends between them would leave the login pod a reply in progress that the
// client has whole (#3078).
func TestALastLineAndItsDoneGoInOneWrite(t *testing.T) {
	st := newMuxStore(t, 1, 2, 3)
	l := st.snapLeg()
	l.reply()
	for _, cmd := range []string{"STAT", "LIST", "UIDL", "RETR 1", "TOP 2 0", "DELE 3", "NOOP", "XYZZY", "QUIT"} {
		l.send(cmd)
		l.reply()
	}
	done := append([]byte{loginproto.FrameControl, 0, byte(len(loginproto.ControlDone))}, loginproto.ControlDone...)
	l.writes.mu.Lock()
	defer l.writes.mu.Unlock()
	n := 0
	for _, w := range l.writes.writes {
		if !bytes.HasSuffix(w, done) {
			continue
		}
		n++
		if len(w) == len(done) || w[0] != loginproto.FrameData {
			t.Errorf("a write % x: want the reply's last data and DONE in it", w)
		}
	}
	if n != 10 {
		t.Errorf("%d writes ended with DONE, want 10", n)
	}
}

// A resumed QUIT whose deletion set names a UID already gone answers +OK: the
// UID counts as deleted, and only the present ones are removed. A QUIT the old
// backend carried out before the break finds the whole set gone and removes
// nothing else.
func TestAResumedQuitCountsAGoneUIDAsDeleted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		present []uint32
		want    string
	}{
		{"one UID of the set gone", []uint32{1, 2}, "[2]"},
		{"the old backend expunged the set", []uint32{1}, "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newMuxStore(t, tc.present...)
			snap := loginproto.NewPOP3Snapshot(1700, []uint32{1, 2, 7})
			for _, m := range []string{"del 2", "del 3"} {
				if err := snap.Apply(m); err != nil {
					t.Fatal(err)
				}
			}
			l := st.resumeLeg(snap, nil)
			l.reply()
			l.send("QUIT")
			if data, _ := l.reply(); data != "+OK yarilo signing off\r\n" {
				t.Fatalf("QUIT %q", data)
			}
			if fmt.Sprint(st.idx.expunged) != tc.want {
				t.Fatalf("expunged %v, want %s", st.idx.expunged, tc.want)
			}
		})
	}
}

// The old session's end leaves the lock that its resume took over: the
// resumed session goes on holding it, and only its own end removes it.
func TestTheOldSessionLeavesTheLockOfItsResume(t *testing.T) {
	st := newMuxStore(t, 1)
	st.opts.LockSession = true
	path := filepath.Join(st.home, "yarilo-pop3-session.lock")
	old := st.snapLeg()
	old.reply()
	resumed := st.resumeLeg(loginproto.NewPOP3Snapshot(1700, []uint32{1}), nil)
	if data, _ := resumed.reply(); !strings.HasPrefix(data, "+OK") {
		t.Fatalf("resume greeting %q", data)
	}
	taken, _ := os.ReadFile(path)
	old.c.Close() //nolint:errcheck
	<-old.done
	if b, err := os.ReadFile(path); err != nil || string(b) != string(taken) {
		t.Fatalf("after the old session ended the lock is %q, %v; want %q", b, err, taken)
	}
	resumed.send("QUIT")
	resumed.reply()
	<-resumed.done
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("after the resumed session ended the lock is there: %v", err)
	}
}

// The backend says END before it ends a session itself, so the login pod
// does not open it again: after the last of too many bad commands, in the
// same write as that reply's DONE, and at the idle timeout.
func TestTheBackendSaysItEndsTheSession(t *testing.T) {
	t.Run("bad commands", func(t *testing.T) {
		st := newMuxStore(t, 1)
		l := st.snapLeg()
		l.reply()
		for range testMaxBadCommands - 1 {
			l.send("XYZZY")
			l.reply()
		}
		l.send("XYZZY")
		data, _ := l.reply()
		if !strings.HasSuffix(data, "-ERR too many errors, closing\r\n") {
			t.Fatalf("last reply %q", data)
		}
		typ, _, msg, err := l.demux.Next()
		if err != nil || typ != loginproto.FrameControl || msg != loginproto.ControlEnd+" bad_commands" {
			t.Fatalf("after the last reply: %d %q %v, want END bad_commands", typ, msg, err)
		}
		<-l.done
		end := append([]byte{loginproto.FrameControl, 0, byte(len(msg))}, msg...)
		l.writes.mu.Lock()
		last := l.writes.writes[len(l.writes.writes)-1]
		l.writes.mu.Unlock()
		if !bytes.HasSuffix(last, end) || last[0] != loginproto.FrameData {
			t.Errorf("the last write % x: want the reply, DONE and END in it", last)
		}
	})
	t.Run("idle", func(t *testing.T) {
		st := newMuxStore(t, 1)
		st.opts.IdleTimeout = 200 * time.Millisecond
		l := st.snapLeg()
		l.reply()
		typ, _, msg, err := l.demux.Next()
		if err != nil || typ != loginproto.FrameControl || msg != loginproto.ControlEnd+" idle" {
			t.Fatalf("at the idle timeout: %d %q %v, want END idle", typ, msg, err)
		}
		<-l.done
	})
}
