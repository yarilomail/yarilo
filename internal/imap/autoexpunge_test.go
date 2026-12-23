package imap_test

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// expungeServer serves one account whose Junk keeps one message.
func expungeServer(t *testing.T) func() *imapclient.Client {
	t.Helper()
	srv := imapserver.New(imapserver.Options{
		Mailbox:   maildir.New(),
		Index:     file.New(),
		Resolver:  &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
		AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
		Namespaces: []imapserver.NamespaceSpec{{Type: imapserver.NamespacePersonal, Prefix: "", Separator: '/',
			List: imapserver.ListYes, Mailboxes: map[string]mailbox.AutoMailbox{"Junk": {Auto: mailbox.AutoNo, AutoexpungeMaxMails: 1}}}},
		AutoexpungeBatch: 1000,
	})
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go srv.Serve(ln) //nolint:errcheck
	return func() *imapclient.Client {
		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		c := imapclient.New(conn, nil)
		if err := c.WaitGreeting(); err != nil {
			t.Fatal(err)
		}
		if err := c.Login("user@test.com", "testpass").Wait(); err != nil {
			t.Fatal(err)
		}
		return c
	}
}

func fillJunk(t *testing.T, c *imapclient.Client, n int) {
	t.Helper()
	if err := c.Create("Junk", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		body := fmt.Sprintf("From: a@b.com\r\nSubject: j%d\r\n\r\nbody\r\n", i)
		ac := c.Append("Junk", int64(len(body)), nil)
		if _, err := ac.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := ac.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := ac.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}

func junkCount(t *testing.T, dial func() *imapclient.Client) uint32 {
	t.Helper()
	c := dial()
	defer c.Close()
	d, err := c.Select("Junk", nil).Wait()
	if err != nil {
		t.Fatal(err)
	}
	return d.NumMessages
}

// The session's end runs the rules once, after the logout was answered; a
// process that is shutting down starts none.
func TestASessionsEndRunsTheFolderRules(t *testing.T) {
	// Registered before the server's TempDir, so it runs after the directory
	// is gone: a session whose end is still on its way when the test returns
	// sees the process stopping and runs nothing in a folder being removed
	// (#2964).
	t.Cleanup(autoexpunge.Resume)
	dial := expungeServer(t)
	counted := func() float64 {
		return testutil.ToFloat64(autoexpunge.MetricForTest(autoexpunge.TriggerIMAP, "count"))
	}
	before := counted()
	c := dial()
	fillJunk(t, c, 3)
	if err := c.Logout().Wait(); err != nil {
		t.Fatalf("the logout was not answered: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for counted()-before < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := junkCount(t, dial); got != 1 {
		t.Errorf("Junk holds %d after the session ended, want 1", got)
	}
	if got := counted() - before; got != 2 {
		t.Errorf("the run counted %v by count, want 2", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	autoexpunge.StopOn(ctx)
	cancel()
	for !autoexpunge.Stopping() {
		time.Sleep(time.Millisecond)
	}
	c = dial()
	for i := range 2 {
		body := fmt.Sprintf("From: a@b.com\r\nSubject: k%d\r\n\r\nbody\r\n", i)
		ac := c.Append("Junk", int64(len(body)), nil)
		if _, err := ac.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := ac.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := ac.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Logout().Wait(); err != nil {
		t.Fatal(err)
	}
	// Still stopping, so this session's end runs nothing either.
	if got := junkCount(t, dial); got != 3 {
		t.Errorf("a stopping process left Junk with %d, want 3", got)
	}
	if got := counted() - before; got != 2 {
		t.Errorf("a stopping process ran the rules: %v by count", got)
	}
}
