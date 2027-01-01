package imap_test

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// resumeStore is one user's mail, shared by every backend a test starts on
// it, as the pods of a tag share their volume.
type resumeStore struct {
	t   *testing.T
	dir string
	// acl and namespaces, when set, go to every backend started on the store.
	acl        bool
	namespaces []imapserver.NamespaceSpec
	index      []file.Option
}

func newResumeStore(t *testing.T) *resumeStore { return &resumeStore{t: t, dir: t.TempDir()} }

func (st *resumeStore) home() string { return filepath.Join(st.dir, "test.com", "user") }

// connListener hands each connection over with the preamble wrap gives it.
type connListener struct {
	net.Listener
	wrap func(net.Conn) net.Conn
}

func (l *connListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.wrap(c), nil
}

// open starts a backend on the store and connects to it as a login pod with
// the given preamble: plain, snapshots asked, or a resume.
func (st *resumeStore) open(maxState int, wrap func(c net.Conn, home string) net.Conn) *loginPodView {
	t := st.t
	t.Helper()
	if maxState == 0 {
		maxState = 64 << 10
	}
	srv := imapserver.New(imapserver.Options{
		Mailbox:            maildir.New(),
		Index:              file.New(st.index...),
		Resolver:           &mailbox.Resolver{Root: st.dir, HomeTemplate: "%d/%n"},
		ResumeStateMaxSize: maxState,
		ACLEnabled:         st.acl,
		Namespaces:         st.namespaces,
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	home := st.home()
	go srv.Serve(&connListener{Listener: ln, wrap: func(c net.Conn) net.Conn { return wrap(c, home) }}) //nolint:errcheck
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })                 //nolint:errcheck
	conn.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	return &loginPodView{t: t, conn: conn, rd: bufio.NewReader(conn), mux: true}
}

func plainMux(c net.Conn, home string) net.Conn {
	return loginproto.NewMuxPreambleConn(c, "user@test.com", home, "sid-plain")
}

func snapping(c net.Conn, home string) net.Conn {
	return loginproto.NewResumePreambleConn(c, "user@test.com", home, "sid-1", nil, nil)
}

func resuming(snap []byte, cont *loginproto.FetchCont) func(net.Conn, string) net.Conn {
	return func(c net.Conn, home string) net.Conn {
		return loginproto.NewResumePreambleConn(c, "user@test.com", home, "sid-1", snap, cont)
	}
}

// greeted reads the frames up to the greeting; a snapshot session's first
// frame is RESUME-OK.
func greeted(t *testing.T, v *loginPodView, snap bool) string {
	t.Helper()
	first := v.next()
	if snap {
		if first != fmt.Sprintf("CONTROL RESUME-OK %d", loginproto.SnapshotVersion) {
			t.Fatalf("first frame %q, want RESUME-OK", first)
		}
		first = v.next()
	}
	return first
}

// upTo reads through the tagged reply and the frames the backend sends after
// it, up to and including TAGGED tag; it returns the data lines and the last
// snapshot seen.
func upTo(t *testing.T, v *loginPodView, tag string) (lines []string, controls []string, snap *loginproto.Snapshot) {
	t.Helper()
	var parts []string
	for {
		l := v.next()
		if !strings.HasPrefix(l, "CONTROL ") {
			lines = append(lines, l)
			continue
		}
		c := strings.TrimPrefix(l, "CONTROL ")
		controls = append(controls, c)
		switch {
		case strings.HasPrefix(c, loginproto.ControlSnapPart+" "):
			parts = append(parts, strings.TrimPrefix(c, loginproto.ControlSnapPart+" "))
		case strings.HasPrefix(c, loginproto.ControlSnap+" "):
			parts = append(parts, strings.TrimPrefix(c, loginproto.ControlSnap+" "))
			b, err := base64.StdEncoding.DecodeString(strings.Join(parts, ""))
			if err != nil {
				t.Fatal(err)
			}
			parts = nil
			if snap, err = loginproto.DecodeSnapshot(b); err != nil {
				t.Fatal(err)
			}
		case c == loginproto.ControlTagged+" "+tag:
			return lines, controls, snap
		}
	}
}

// seed puts n messages in INBOX through a plain session.
func (st *resumeStore) seed(n int) {
	v := st.open(0, plainMux)
	v.next()
	for i := 1; i <= n; i++ {
		msg := fmt.Sprintf("Subject: m%d\r\n\r\nbody %d\r\n", i, i)
		v.send(fmt.Sprintf("a%d APPEND INBOX {%d+}\r\n%s\r\n", i, len(msg), msg))
		v.through(fmt.Sprintf("a%d", i))
	}
	v.conn.Close() //nolint:errcheck
}

// expunge deletes the message with uid through another plain session.
func (st *resumeStore) expunge(uid int) {
	v := st.open(0, plainMux)
	v.next()
	v.send("s SELECT INBOX\r\n")
	v.through("s")
	v.send(fmt.Sprintf("d UID STORE %d +FLAGS (\\Deleted)\r\n", uid))
	v.through("d")
	v.send("e EXPUNGE\r\n")
	v.through("e")
	v.conn.Close() //nolint:errcheck
}

// flag sets a flag on the message with uid through another plain session.
func (st *resumeStore) flag(uid int, flag string) {
	v := st.open(0, plainMux)
	v.next()
	v.send("s SELECT INBOX\r\n")
	v.through("s")
	v.send(fmt.Sprintf("f UID STORE %d +FLAGS (%s)\r\n", uid, flag))
	v.through("f")
	v.conn.Close() //nolint:errcheck
}

func has(lines []string, prefix string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// SELECT opens the view with VIEW before its untagged data and closes it with
// a snapshot before TAGGED; the snapshot describes what the client was told.
// A NOOP with no news sends no snapshot.
func TestTheBackendSnapshotsTheClientsView(t *testing.T) {
	st := newResumeStore(t)
	st.seed(3)
	v := st.open(0, snapping)
	if g := greeted(t, v, true); !strings.HasPrefix(g, "* PREAUTH") {
		t.Fatalf("greeting %q", g)
	}
	v.send("s1 SELECT INBOX\r\n")
	if first := v.next(); first != "CONTROL "+loginproto.ControlView {
		t.Fatalf("SELECT began with %q, want VIEW", first)
	}
	lines, controls, snap := upTo(t, v, "s1")
	if !has(lines, "* 3 EXISTS") || snap == nil {
		t.Fatalf("SELECT: lines %q controls %q", lines, controls)
	}
	if snap.Selected != "INBOX" || snap.ViewCount != 3 || snap.ViewUIDNext != 4 || snap.UIDValidity == 0 || snap.ViewModSeq == 0 {
		t.Fatalf("snapshot %+v", snap)
	}
	v.send("n1 NOOP\r\n")
	_, controls, snap = upTo(t, v, "n1")
	if snap != nil || len(controls) != 1 {
		t.Fatalf("NOOP with no news sent %q", controls)
	}
}

// selectSnapshot opens a snapshot session, selects INBOX and returns the
// encoded snapshot it left.
func selectSnapshot(t *testing.T, st *resumeStore) []byte {
	t.Helper()
	v := st.open(0, snapping)
	greeted(t, v, true)
	v.send("s1 SELECT INBOX\r\n")
	_, _, snap := upTo(t, v, "s1")
	v.conn.Close() //nolint:errcheck
	return snap.Encode()
}

// A resumed session is selected with no SELECT; what changed since the
// snapshot reaches the client at its next command: the expunge as EXPUNGE by
// the old numbering, the new message as EXISTS.
func TestAResumedSessionTellsWhatChangedSince(t *testing.T) {
	st := newResumeStore(t)
	st.seed(3)
	snap := selectSnapshot(t, st)
	st.expunge(2)
	st.seed(1)

	v := st.open(0, resuming(snap, nil))
	if g := greeted(t, v, true); !strings.HasPrefix(g, "* PREAUTH") {
		t.Fatalf("resume greeting %q", g)
	}
	v.send("n1 NOOP\r\n")
	lines, _, after := upTo(t, v, "n1")
	if !has(lines, "* 2 EXPUNGE") || !has(lines, "* 3 EXISTS") || !has(lines, "n1 OK") {
		t.Fatalf("after the resume NOOP got %q", lines)
	}
	if after == nil || after.ViewCount != 3 {
		t.Fatalf("snapshot after the changes %+v", after)
	}
	v.send("f1 UID FETCH 1:* (UID)\r\n")
	lines, _, _ = upTo(t, v, "f1")
	if !has(lines, "* 1 FETCH (UID 1)") || !has(lines, "* 2 FETCH (UID 3)") || !has(lines, "* 3 FETCH (UID 4)") {
		t.Fatalf("FETCH after the resume %q", lines)
	}
}

// A snapshot the backend cannot stand behind ends the session with BYE before
// any command: a view it cannot rebuild, another UIDVALIDITY, a folder that is
// not there, one that does not decode, one over the bound.
func TestAResumeTheBackendCannotRebuildIsRefused(t *testing.T) {
	st := newResumeStore(t)
	st.seed(2)
	good, err := loginproto.DecodeSnapshot(selectSnapshot(t, st))
	if err != nil {
		t.Fatal(err)
	}
	mut := func(f func(s *loginproto.Snapshot)) []byte {
		c := *good
		f(&c)
		return c.Encode()
	}
	big := *good
	big.SearchRes = strings.Repeat("1,", 1000) + "1"
	for _, tc := range []struct {
		name     string
		snap     []byte
		maxState int
	}{
		{"count the folder does not rebuild", mut(func(s *loginproto.Snapshot) { s.ViewCount = 5 }), 0},
		{"other uidvalidity", mut(func(s *loginproto.Snapshot) { s.UIDValidity++ }), 0},
		{"folder not there", mut(func(s *loginproto.Snapshot) { s.Selected = "Gone" }), 0},
		{"extension not offered", mut(func(s *loginproto.Snapshot) { s.Enabled = []string{"X-NOPE"} }), 0},
		{"notify not JSON", mut(func(s *loginproto.Snapshot) { s.Notify = "{" }), 0},
		{"does not decode", []byte{loginproto.SnapshotVersion, 0xff}, 0},
		{"over the bound", big.Encode(), 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := st.open(tc.maxState, resuming(tc.snap, nil))
			if g := greeted(t, v, true); !strings.HasPrefix(g, "* BYE [UNAVAILABLE]") {
				t.Fatalf("greeting %q, want BYE [UNAVAILABLE]", g)
			}
		})
	}
}

// A FETCH continued from a resume writes exactly the bytes of the first reply
// past the point given, the tagged reply after them, and nothing before.
func TestAContinuedFetchWritesTheRestOfTheReply(t *testing.T) {
	st := newResumeStore(t)
	st.seed(3)
	snap := selectSnapshot(t, st)
	cmd := "f7 FETCH 2:3 (UID BODY.PEEK[])\r\n"

	// The whole reply, from a session that did not break; LIT names each
	// message before its reply.
	v := st.open(0, resuming(snap, nil))
	greeted(t, v, true)
	v.send(cmd)
	lines, controls, _ := upTo(t, v, "f7")
	if !has(controls, loginproto.ControlFetchMsg+" 2") || !has(controls, loginproto.ControlFetchMsg+" 3") {
		t.Fatalf("FETCH of sections sent %q, want LIT before each message", controls)
	}
	whole := strings.Join(lines, "")
	start := strings.Index(whole, "* 2 FETCH")
	if start < 0 {
		t.Fatalf("no reply for message 2 in %q", whole)
	}
	msg2 := whole[start:]
	skip := strings.Index(msg2, "body 2") + 2 // inside the literal

	v = st.open(0, resuming(snap, &loginproto.FetchCont{UID: 2, Skip: int64(skip), Command: []byte(cmd)}))
	greeted(t, v, true)
	lines, _, _ = upTo(t, v, "f7")
	if got, want := strings.Join(lines, ""), msg2[skip:]; got != want {
		t.Fatalf("continued reply\n%q\nwant\n%q", got, want)
	}
}

// A continued FETCH that passes the message without meeting it closes the
// connection: the client holds part of a reply nothing can finish.
func TestAContinuedFetchThatPassesItsMessageCloses(t *testing.T) {
	st := newResumeStore(t)
	st.seed(3)
	snap := selectSnapshot(t, st)
	v := st.open(0, resuming(snap, &loginproto.FetchCont{UID: 2, Skip: 3, Command: []byte("f FETCH 3 (UID BODY.PEEK[])\r\n")}))
	greeted(t, v, true)
	v.conn.SetReadDeadline(time.Now().Add(3 * time.Second)) //nolint:errcheck
	rest, err := io.ReadAll(v.rd)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("the connection stayed open and silent after %q", rest)
	}
}

// A FETCH to continue whose message changed since the view, or is gone, is
// refused: its reply would not be the same bytes.
func TestAContinuedFetchOfAChangedMessageIsRefused(t *testing.T) {
	st := newResumeStore(t)
	st.seed(2)
	snap := selectSnapshot(t, st)
	v := st.open(0, plainMux)
	v.next()
	v.send("s SELECT INBOX\r\nf UID STORE 2 +FLAGS (\\Flagged)\r\n")
	v.through("f")
	v.conn.Close() //nolint:errcheck
	for _, uid := range []uint32{2, 9} {
		v := st.open(0, resuming(snap, &loginproto.FetchCont{UID: uid, Skip: 3, Command: []byte("f FETCH 1:* (BODY.PEEK[])\r\n")}))
		if g := greeted(t, v, true); !strings.HasPrefix(g, "* BYE [UNAVAILABLE]") {
			t.Fatalf("uid %d: greeting %q, want BYE", uid, g)
		}
	}
}
