package lmtp

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// After QUIT the server closes the connection at once, after a delivery and
// without one.
func TestQUITClosesTheConnection(t *testing.T) {
	for _, deliver := range []bool{false, true} {
		name := map[bool]string{false: "no delivery", true: "after a delivery"}[deliver]
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			srv := New(testOpts(Options{
				Hostname: "lmtp.test",
				Config:   config.LMTPProtocolConfig{ReadTimeout: 5, WriteTimeout: 5},
				Mailbox:  maildir.New(),
				Index:    fileindex.New(),
				Resolver: &mailbox.Resolver{Root: dir, HomeTemplate: "%d/%n"},
				UserdbLookup: func(_ context.Context, user string) (*mailbox.UserInfo, error) {
					return &mailbox.UserInfo{Username: user, Home: filepath.Join(dir, user), Driver: "maildir"}, nil
				},
			}))
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() }) //nolint:errcheck
			go func() { _ = srv.Serve(ln) }()

			conn, sc := dialLMTP(t, ln.Addr().String())
			conv := "LHLO mta.test\r\n"
			if deliver {
				conv += "MAIL FROM:<a@external.test>\r\nRCPT TO:<alice@example.com>\r\nDATA\r\nSubject: x\r\n\r\nbody\r\n.\r\n"
			}
			conv += "QUIT\r\n"
			if _, err := conn.Write([]byte(conv)); err != nil {
				t.Fatal(err)
			}
			conn.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck
			for sc.Scan() && !strings.HasPrefix(sc.Text(), "221") {
			}
			if !strings.HasPrefix(sc.Text(), "221") {
				t.Fatalf("no 221 to QUIT: %v", sc.Err())
			}
			conn.SetReadDeadline(time.Now().Add(time.Second)) //nolint:errcheck
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("after QUIT the connection is still open a second later: %v", err)
			}
		})
	}
}
