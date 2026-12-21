package backendapi

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type onePassdb struct{ user, pass string }

func (p onePassdb) Authenticate(username, password, _, _ string) (*protocol.AuthResponse, error) {
	if username == p.user && password == p.pass {
		return &protocol.AuthResponse{Result: protocol.AuthOK, Username: username}, nil
	}
	return &protocol.AuthResponse{Result: protocol.AuthFail}, nil
}

// The welcome keeps its record in the METADATA dict, which IMAP clients
// without METADATA never reach: the welcomed user, logged in from such a
// client, reads the welcome and cannot read the dict, and the record still
// answers a second welcome.
func TestTheWelcomeServesAClientWithoutMetadata(t *testing.T) {
	w := newWelcomeFixture(t, "maildir", true)
	if code, body := w.create(t, newUser); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, a := w.welcome(t); code != http.StatusOK || a.Status != "welcomed" {
		t.Fatalf("welcome: %d %+v", code, a)
	}

	srv := imapserver.New(imapserver.Options{
		Mailbox: w.mb, Index: file.New(),
		Resolver:              &mailbox.Resolver{Root: strings.TrimSuffix(w.info.Home, "/example.com/new"), HomeTemplate: "%d/%n"},
		AuthRelay:             authtest.RelayTo(t, onePassdb{newUser, "pw"}),
		MetadataDict:          w.meta,
		MetadataOffForClients: true,
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(ln) //nolint:errcheck
	c, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second)) //nolint:errcheck
	rd := bufio.NewReader(c)
	rd.ReadString('\n') //nolint:errcheck
	n := 0
	cmd := func(s string) string {
		n++
		tag := fmt.Sprintf("t%d", n)
		fmt.Fprintf(c, "%s %s\r\n", tag, s)
		var b strings.Builder
		for {
			l, err := rd.ReadString('\n')
			if err != nil {
				t.Fatalf("%s: %v (so far %q)", s, err, b.String())
			}
			b.WriteString(l)
			if strings.HasPrefix(l, tag+" ") {
				return b.String()
			}
		}
	}
	if out := cmd(`LOGIN "` + newUser + `" "pw"`); !strings.Contains(out, " OK") {
		t.Fatalf("login:\n%s", out)
	}
	if out := cmd("CAPABILITY"); strings.Contains(out, " METADATA") {
		t.Fatalf("METADATA offered:\n%s", out)
	}
	if out := cmd("SELECT INBOX"); !strings.Contains(out, "* 1 EXISTS") {
		t.Fatalf("SELECT:\n%s", out)
	}
	if out := cmd("FETCH 1 (BODY.PEEK[TEXT])"); !strings.Contains(out, "Hello new@example.com.") {
		t.Fatalf("FETCH:\n%s", out)
	}
	if out := cmd(`GETMETADATA (DEPTH infinity) "" /private`); strings.Contains(out, "welcome") {
		t.Fatalf("the welcome record reached the client:\n%s", out)
	}
	if code, a := w.welcome(t); code != http.StatusConflict || !strings.Contains(a.Error, "already welcomed") {
		t.Fatalf("second welcome: %d %+v", code, a)
	}
}
