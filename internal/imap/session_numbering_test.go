package imap_test

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// numberingServer seeds INBOX with n messages, UID i with subject "m<i>", and
// hands back a dialer for sessions logged in with INBOX selected.
func numberingServer(t *testing.T, n int) func() (net.Conn, *bufio.Reader) {
	t.Helper()
	root := t.TempDir()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	info, _ := resolver.UserInfo("user@test.com", "")
	box := maildir.New().OpenUser(info)
	if err := box.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	ui := fileindex.New().OpenUser(info)
	f, err := ui.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatalf("open folder: %v", err)
	}
	for i := 1; i <= n; i++ {
		raw := fmt.Sprintf("Message-ID: <m%d@x>\r\nSubject: m%d\r\nDate: Sun, 1 Mar 2026 10:00:%02d +0000\r\n\r\nbody\r\n", i, i, i)
		name, vsize, guid, err := box.Save("INBOX", strings.NewReader(raw), uint32(i), int64(len(raw)), nil, nil, [16]byte{})
		if err != nil {
			t.Fatalf("save: %v", err)
		}
		meta := &mailbox.MessageMeta{UID: uint32(i), Size: uint32(len(raw)), VSize: vsize, GUID: guid,
			InternalDate: time.Date(2026, 3, 1, 10, 0, i, 0, time.UTC)}
		if err := mailboxbase.NameSaved(box, "INBOX", name, meta); err != nil {
			t.Fatalf("name: %v", err)
		}
		meta.GUID = guid
		if err := ui.AppendMessage(f.ID, meta); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	ui.Close()  //nolint:errcheck
	box.Close() //nolint:errcheck
	srv := imapserver.New(imapserver.Options{
		Mailbox: maildir.New(), Index: fileindex.New(), Resolver: resolver,
		AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	return func() (net.Conn, *bufio.Reader) {
		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		rd := bufio.NewReader(conn)
		readUntilTag(t, rd, "")
		command(t, conn, rd, "a1", "LOGIN user@test.com testpass")
		command(t, conn, rd, "a2", "SELECT INBOX")
		return conn, rd
	}
}

// heldBack opens session A on 9 messages, then session B expunges 1:5: A has
// not been told, so its view still holds them and its 6 is UID 6.
func heldBack(t *testing.T) (net.Conn, *bufio.Reader) {
	t.Helper()
	dial := numberingServer(t, 9)
	a, ra := dial()
	command(t, a, ra, "a3", "FETCH 1:9 (UID)")
	b, rb := dial()
	command(t, b, rb, "b1", `STORE 1:5 +FLAGS.SILENT (\Deleted)`)
	command(t, b, rb, "b2", "EXPUNGE")
	return a, ra
}

func untagged(lines []string, prefix string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

// SEARCH, SORT and THREAD answer in the session's numbering while another
// session's expunges are held back from it (RFC 9051 §7.5.1, #3067): the
// folder's numbering named other messages than the ones that matched.
func TestSearchAnswersInTheSessionNumbering(t *testing.T) {
	for _, tc := range []struct{ cmd, prefix, want string }{
		{"SEARCH ALL", "* SEARCH", "* SEARCH 6 7 8 9"},
		{"SEARCH 6", "* SEARCH", "* SEARCH 6"},
		{"SEARCH SUBJECT m7", "* SEARCH", "* SEARCH 7"},
		{"UID SEARCH 6", "* SEARCH", "* SEARCH 6"},
		{"SORT (ARRIVAL) UTF-8 ALL", "* SORT", "* SORT 6 7 8 9"},
		{"THREAD ORDEREDSUBJECT UTF-8 ALL", "* THREAD", "* THREAD (6)(7)(8)(9)"},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			a, ra := heldBack(t)
			got := untagged(command(t, a, ra, "a4", tc.cmd), tc.prefix)
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("%s = %q, want %q", tc.cmd, got, tc.want)
			}
		})
	}
}

// The reply to a session's own EXPUNGE names its messages in the session's
// numbering, and the held expunges of the other session follow, highest
// first (RFC 9051 §7.5.1, #3068).
func TestTheOwnExpungeAnswersInTheSessionNumbering(t *testing.T) {
	for _, tc := range []struct {
		name     string
		held     bool
		expunges []string
		uids     []string
	}{
		{name: "no other session", held: false,
			expunges: []string{"* 7 EXPUNGE"},
			uids:     []string{"1", "2", "3", "4", "5", "6", "8", "9"}},
		{name: "five expunges held back", held: true,
			expunges: []string{"* 7 EXPUNGE", "* 5 EXPUNGE", "* 4 EXPUNGE", "* 3 EXPUNGE", "* 2 EXPUNGE", "* 1 EXPUNGE"},
			uids:     []string{"6", "8", "9"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a net.Conn
			var ra *bufio.Reader
			if tc.held {
				a, ra = heldBack(t)
			} else {
				a, ra = numberingServer(t, 9)()
			}
			command(t, a, ra, "a4", `STORE 7 +FLAGS.SILENT (\Deleted)`)
			got := untagged(command(t, a, ra, "a5", "EXPUNGE"), "* ")
			if strings.Join(got, "|") != strings.Join(tc.expunges, "|") {
				t.Errorf("EXPUNGE told %q, want %q", got, tc.expunges)
			}
			var uids []string
			for _, l := range untagged(command(t, a, ra, "a6", "FETCH 1:* (UID)"), "* ") {
				if i := strings.Index(l, "UID "); i >= 0 {
					uids = append(uids, strings.TrimRight(l[i+4:], ")"))
				}
			}
			if strings.Join(uids, " ") != strings.Join(tc.uids, " ") {
				t.Errorf("after EXPUNGE the session holds UIDs %v, want %v", uids, tc.uids)
			}
		})
	}
}
