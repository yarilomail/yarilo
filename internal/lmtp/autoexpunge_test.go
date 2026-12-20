package lmtp

import (
	"fmt"
	"strings"
	"testing"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// answeredSink counts what the folder held when each recipient was answered.
type answeredSink struct {
	t      *testing.T
	ui     *mailbox.UserInfo
	folder string
	held   []int
}

func (s *answeredSink) SetStatus(_ string, err error) {
	if err != nil {
		s.t.Errorf("delivery failed: %v", err)
	}
	s.held = append(s.held, messagesIn(s.t, s.ui, s.folder))
}

// A delivery runs the recipient's rules once it is answered: the answer sees
// the folder past its count, the next delivery finds it back at its count.
func TestADeliveryRunsTheRecipientsRulesAfterItsAnswer(t *testing.T) {
	for _, drv := range []struct {
		name string
		new  func() mailbox.MailboxBackend
	}{
		{"maildir", func() mailbox.MailboxBackend { return maildir.New() }},
		{"sdbox", func() mailbox.MailboxBackend { return dboxv2.New() }},
		{"mdbox", func() mailbox.MailboxBackend { return mdbox.New() }},
	} {
		t.Run(drv.name, func(t *testing.T) {
			root := t.TempDir()
			resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
			s := &session{opts: testOpts(Options{
				Mailbox: drv.new(), Index: fileindex.New(), Resolver: resolver,
				Config:           config.LMTPProtocolConfig{SaveToDetailMailbox: true},
				AutoexpungeBatch: 1000,
				Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", Inbox: true,
					Mailboxes: map[string]config.NamespaceMailboxConfig{"Junk": {Auto: "subscribe", AutoexpungeMaxMails: 2}}}},
			})}
			ui, err := resolver.UserInfo("alice@example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			sink := &answeredSink{t: t, ui: ui, folder: "Junk"}
			for i := range 4 {
				s.from = "sender@x"
				s.rcpts = []string{"alice+Junk@example.com"}
				if err := s.LMTPData(strings.NewReader(fmt.Sprintf("Subject: d%d\r\n\r\nbody\r\n", i)), sink); err != nil {
					t.Fatalf("LMTPData: %v", err)
				}
			}
			if fmt.Sprint(sink.held) != "[1 2 3 3]" {
				t.Errorf("Junk held %v at the answers, want [1 2 3 3]", sink.held)
			}
			if n := messagesIn(t, ui, "Junk"); n != 2 {
				t.Errorf("Junk holds %d after the deliveries, want 2", n)
			}
		})
	}
}
