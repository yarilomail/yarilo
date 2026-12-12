package imap_test

import (
	"bytes"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func vsizeStopped(t *testing.T) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == "fileindex_vsize_stopped_total" {
			return mf.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return 0
}

var (
	sizeRe    = regexp.MustCompile(`RFC822\.SIZE (\d+)`)
	literalRe = regexp.MustCompile(`(?:BODY\[\]|RFC822) \{(\d+)\}`)
)

// BODY[] and RFC822 are the stored stream as served, so their literal is
// RFC822.SIZE: a message of 0 bytes is served as 0, not as an empty header
// written back as CRLF, and a message with bare LFs as its CRLF form.
func TestWholeMessageLiteralIsItsSize(t *testing.T) {
	for name, stored := range map[string][]byte{
		"empty":         nil,
		"bare LF":       []byte("From: a@b\nSubject: s\n\nline one\nline two\n"),
		"no header end": []byte("not a header line\r\n"),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			srv := imapserver.New(imapserver.Options{
				Mailbox: maildir.New(), Index: file.New(),
				Resolver:  &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"},
				AuthRelay: authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
			})
			ln, _ := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			go srv.Serve(ln) //nolint:errcheck
			t.Cleanup(func() { ln.Close() })
			c := dialRaw(t, ln.Addr().String())
			c.login()
			c.cmd(`SELECT INBOX`)
			c.cmd(`LOGOUT`)
			if err := os.WriteFile(filepath.Join(root, "test.com", "user", "Maildir", "new", "m1"), stored, 0o600); err != nil {
				t.Fatal(err)
			}
			// A record of 0 bytes holds the size aggregate, which the folder
			// fills on its own: counted, not warned about.
			var warned bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&warned, &slog.HandlerOptions{Level: slog.LevelWarn})))
			before := vsizeStopped(t)
			c = dialRaw(t, ln.Addr().String())
			c.login()
			c.cmd(`SELECT INBOX`)
			slog.SetDefault(prev)
			if name == "empty" && vsizeStopped(t) <= before {
				t.Fatal("a record without a size was not counted")
			}
			if strings.Contains(warned.String(), "without a size") {
				t.Fatalf("warned: %s", warned.String())
			}
			for _, item := range []string{"RFC822.SIZE BODY.PEEK[]", "RFC822.SIZE RFC822"} {
				out := c.cmd(`FETCH 1 (` + item + `)`)
				size, lit := sizeRe.FindStringSubmatch(out), literalRe.FindStringSubmatch(out)
				if size == nil || lit == nil {
					t.Fatalf("%s: %q", item, out)
				}
				want, _ := strconv.Atoi(size[1])
				if got, _ := strconv.Atoi(lit[1]); got != want {
					t.Fatalf("%s: literal of %d bytes against RFC822.SIZE %d: %q", item, got, want, out)
				}
			}
		})
	}
}
