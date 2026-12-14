package jmap

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/msgcache"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// What JMAP writes back is what IMAP answers with: the cached envelope keeps
// the header's own text, or a later FETCH hands out decoded 8-bit (#2008).
func TestEmailGetCachesTheEnvelopeAsTheMessageWroteIt(t *testing.T) {
	s, id, home := storedServerWithMessageAt(t, richMessage, 0)
	emailGet(t, s, `{"accountId":"`+testAccount+`","ids":["`+id+`"],
		"properties":`+envelopeProps+`}`)

	text := cachedEnvelopeText(t, home)
	if !strings.Contains(text, "=?utf-8?B?") {
		t.Errorf("the cached envelope carries %q, want the header's own encoded word", text)
	}
	if strings.Contains(text, "Привіт") {
		t.Errorf("the cached envelope was decoded: %q", text)
	}
}

// cachedEnvelopeText reads back what the cache holds for INBOX uid 1.
func cachedEnvelopeText(t *testing.T, home string) string {
	t.Helper()
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
	ui := file.New().OpenUser(info)
	defer ui.Close() //nolint:errcheck
	f, err := ui.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatalf("open folder: %v", err)
	}
	fc := msgcache.Open(ui, f.ID, msgcache.Options{})
	if fc == nil {
		t.Fatal("the folder has no envelope cache")
	}
	defer fc.Close() //nolint:errcheck
	msgs, err := ui.GetMessages(f.ID, mailbox.SeqSet{})
	if err != nil || len(msgs) == 0 {
		t.Fatalf("read records: %v", err)
	}
	text, ok := fc.EnvelopeText(msgs[0])
	if !ok {
		t.Fatal("Email/get left no envelope in the cache")
	}
	return text
}

// A request naming preview and no header property still reads and writes the
// preview record IMAP PREVIEW answers from. It opened no cache at all, so the
// preview was made on every request and IMAP never saw it.
func TestEmailGetPreviewOnlyWritesTheSharedRecord(t *testing.T) {
	msg := "From: a@example.test\r\nTo: b@example.test\r\nSubject: html\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p>fish &amp; chips</p>\r\n"
	s, id, home := storedServerWithMessageAt(t, msg, 0)
	email := firstEmail(t, emailGet(t, s, `{"accountId":"`+testAccount+`","ids":["`+id+`"],
		"properties":["id","preview"]}`))
	if got := email["preview"]; got != "fish & chips" {
		t.Fatalf("preview = %v, want %q", got, "fish & chips")
	}

	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
	ui := file.New().OpenUser(info)
	defer ui.Close() //nolint:errcheck
	f, err := ui.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatalf("open folder: %v", err)
	}
	fc := msgcache.Open(ui, f.ID, msgcache.Options{})
	if fc == nil {
		t.Fatal("the folder has no cache")
	}
	defer fc.Close() //nolint:errcheck
	msgs, err := ui.GetMessages(f.ID, mailbox.SeqSet{})
	if err != nil || len(msgs) == 0 {
		t.Fatalf("read records: %v", err)
	}
	if text, ok := fc.Preview(msgs[0]); !ok || text != "fish & chips" {
		t.Errorf("cached preview = %q (present %v), want %q", text, ok, "fish & chips")
	}
}
