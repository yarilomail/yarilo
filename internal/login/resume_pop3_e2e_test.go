package login

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// seedPOP3 delivers n messages to alice's INBOX on the store the pods share.
func (st *e2eStack) seedPOP3(n int) string {
	t := st.t
	t.Helper()
	res := &mailbox.Resolver{Root: st.root, HomeTemplate: "%d/%n"}
	info, err := res.UserInfo("alice@test.com", "")
	if err != nil {
		t.Fatal(err)
	}
	info.Driver = "maildir"
	box := maildir.New().OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	idx := file.New().OpenUser(info)
	f, err := idx.OpenFolder("INBOX", 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		raw := fmt.Sprintf("From: a@b\r\nSubject: m%d\r\n\r\nbody %d\r\n", i+1, i+1)
		saved, vsize, guid, serr := box.Save("INBOX", strings.NewReader(raw), 0, int64(len(raw)), nil, nil, [16]byte{})
		if serr != nil {
			t.Fatal(serr)
		}
		m := &mailbox.MessageMeta{Size: uint32(len(raw)), VSize: vsize, GUID: guid}
		if err := mailboxbase.RecordSaved(idx, box, f.ID, "INBOX", saved, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := mailboxbase.Open(box, idx).Folder("INBOX", 1); err != nil {
		t.Fatal(err)
	}
	box.Close() //nolint:errcheck
	idx.Close() //nolint:errcheck
	return filepath.Join(info.Home, "Maildir", "cur")
}

// A POP3 session outlives the removal of its backend: after DELE 1 and RETR 2
// on the old backend, the next backend answers STAT and LIST from the same
// listing and marks, and its QUIT removes message 1 and marks message 2 read
// (docs-internal#652 §8).
func TestAPOP3SessionOutlivesTheRemovalOfItsBackend(t *testing.T) {
	st := newE2EStackFor(t, ProtocolPOP3, true, true)
	cur := st.seedPOP3(3)
	before := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolPOP3)))
	srv, cli := pipePair(t)
	startSession(t, st.login, srv)
	cli.SetDeadline(time.Now().Add(20 * time.Second)) //nolint:errcheck
	c := &pop3Client{t: t, conn: cli, rd: bufio.NewReader(cli)}
	c.line()
	c.send("USER alice@test.com")
	c.line()
	c.send("PASS pw")
	if l := c.line(); !strings.HasPrefix(l, "+OK") {
		t.Fatalf("login: %q", l)
	}
	c.send("DELE 1")
	if l := c.line(); !strings.HasPrefix(l, "+OK") {
		t.Fatalf("DELE: %q", l)
	}
	c.send("RETR 2")
	if r := c.multi(); !strings.Contains(r, "Subject: m2") {
		t.Fatalf("RETR: %q", r)
	}
	old := st.backendOf()
	st.remove(old)
	st.pods[old].end()
	c.send("STAT")
	if l := c.line(); !strings.HasPrefix(l, "+OK 2 ") {
		t.Fatalf("STAT across the move: %q", l)
	}
	c.send("LIST")
	if r := c.multi(); strings.Contains(r, "\r\n1 ") || !strings.Contains(r, "\r\n2 ") || !strings.Contains(r, "\r\n3 ") {
		t.Fatalf("LIST across the move: %q", r)
	}
	c.send("QUIT")
	if l := c.line(); !strings.HasPrefix(l, "+OK") {
		t.Fatalf("QUIT: %q", l)
	}
	if got := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolPOP3))) - before; got != 1 {
		t.Fatalf("sessions resumed %v, want 1", got)
	}
	if now := st.backendOf(); now == old {
		t.Fatalf("the director still routes to the removed backend %s", old)
	}
	ents, err := os.ReadDir(cur)
	if err != nil {
		t.Fatal(err)
	}
	var seen int
	for _, e := range ents {
		if _, flags, ok := strings.Cut(e.Name(), ":2,"); ok && strings.Contains(flags, "S") {
			seen++
		}
	}
	if len(ents) != 2 || seen != 1 {
		t.Fatalf("cur/ has %d messages, %d read: %v; want 2 and 1", len(ents), seen, ents)
	}
}

// The backend's limit of bad commands still ends a resumable session: the
// login pod does not open it again on the next backend.
func TestTooManyBadPOP3CommandsEndTheSessionEndToEnd(t *testing.T) {
	st := newE2EStackFor(t, ProtocolPOP3, true, true)
	st.seedPOP3(1)
	before := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolPOP3)))
	srv, cli := pipePair(t)
	startSession(t, st.login, srv)
	cli.SetDeadline(time.Now().Add(20 * time.Second)) //nolint:errcheck
	c := &pop3Client{t: t, conn: cli, rd: bufio.NewReader(cli)}
	c.line()
	c.send("USER alice@test.com")
	c.line()
	c.send("PASS pw")
	c.line()
	var last string
	for range 20 {
		c.send("XYZZY")
		last = c.line()
	}
	if !strings.HasPrefix(last, "-ERR") {
		t.Fatalf("last bad command answered %q", last)
	}
	c.send("STAT")
	if r := c.rest(); !strings.Contains(r, "too many errors") || strings.Contains(r, "+OK") {
		t.Fatalf("after the limit the client read %q, want the backend's last line and the close", r)
	}
	if got := testutil.ToFloat64(sessionsResumed.WithLabelValues(string(ProtocolPOP3))) - before; got != 0 {
		t.Fatalf("sessions resumed %v, want 0", got)
	}
}
