package lmtp

import (
	"fmt"
	"net"
	"strings"
	"testing"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// A percentage grace is of the effective limit, after quota_storage_percentage:
// a 1,000,000-byte rule scaled to 50 % is 500,000, so 10 % grace lets a delivery
// reach 550,000 and not 560,000. Taken from the rule it would be 600,000.
func TestAPercentageGraceIsOfTheScaledLimit(t *testing.T) {
	for _, tc := range []struct {
		body int
		ok   bool
	}{{540000, true}, {560000, false}} {
		dir := t.TempDir()
		resolver := &mailbox.Resolver{Root: dir, HomeTemplate: "%d/%n", DefaultQuotaRules: []string{"*:bytes=1000000"}}
		mb := maildir.New()
		box := mb.OpenUser(mustUserInfo(resolver, "alice@example.com"))
		if err := box.Init(); err != nil {
			t.Fatal(err)
		}
		box.Close() //nolint:errcheck
		srv := New(testOpts(Options{Hostname: "lmtp.test", Config: config.LMTPProtocolConfig{ReadTimeout: 5, WriteTimeout: 5},
			Mailbox: mb, Index: fileindex.New(), Resolver: resolver, QuotaEngine: true,
			QuotaPolicy: quota.Policy{StoragePercentage: 50, MessagePercentage: 100, StorageGracePercent: 10}}))
		ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() { _ = srv.Serve(ln) }()
		w := dialWire(t, ln.Addr().String())
		w.cmd("LHLO mta.test")
		w.cmd("MAIL FROM:<a@external.test>")
		w.cmd("RCPT TO:<alice@example.com>")
		if r := w.cmd("DATA"); !strings.HasPrefix(r, "354") {
			t.Fatalf("DATA: %s", r)
		}
		line := strings.Repeat("x", 76) + "\r\n"
		fmt.Fprintf(w.c, "Subject: size\r\n\r\n%s.\r\n", strings.Repeat(line, tc.body/len(line)))
		r := w.reply()
		if strings.HasPrefix(r, "250") != tc.ok {
			t.Errorf("a %d-byte delivery on a 500,000-byte scaled limit with 10%% grace answered %q, want accepted %v", tc.body, r, tc.ok)
		}
	}
}
