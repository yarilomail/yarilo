package backendapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type dedupAnswer struct {
	Mailbox  string `json:"mailbox"`
	GUID     string `json:"mailbox-guid"`
	Expunged int    `json:"expunged"`
	Failed   int    `json:"failed"`
	Error    string `json:"error"`
}

func (f *saveFixture) deduplicate(t *testing.T, byMessageID bool, query string) (int, []dedupAnswer, string) {
	t.Helper()
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/deduplicate", "",
		map[string]any{"user": newUser, "by_message_id": byMessageID, "query": query})
	if code != http.StatusOK {
		return code, nil, string(data)
	}
	var lines []dedupAnswer
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var l dedupAnswer
		if err := dec.Decode(&l); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("answer %q: %v", data, err)
			}
			break
		}
		lines = append(lines, l)
	}
	return code, lines, string(data)
}

// put saves raw into folder, made first if it is not INBOX, with guid kept
// when given.
func (f *saveFixture) put(t *testing.T, folder, guid, raw string) {
	t.Helper()
	if folder != "INBOX" {
		if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": newUser, "folder": folder}); code != http.StatusOK && !strings.Contains(string(body), "exists") {
			t.Fatalf("create %s: %d %s", folder, code, body)
		}
	}
	q := url.Values{"folder": {folder}}
	if guid != "" {
		q.Set("guid", guid)
	}
	if code, a := f.save(t, q, raw); code != http.StatusOK {
		t.Fatalf("save into %s: %d %+v", folder, code, a)
	}
}

const (
	dupGUID  = "0123456789abcdef0123456789abcdef"
	dupGUID2 = "fedcba9876543210fedcba9876543210"
)

// By GUID the later copy in a folder goes and the first stays; a copy in
// another folder is compared within its own folder only, so it stays.
func TestMessageDeduplicateByGUID(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := newSaveFixture(t, driver)
			f.put(t, "INBOX", dupGUID, "Subject: first\r\n\r\na\r\n")
			f.put(t, "INBOX", dupGUID2, "Subject: other\r\n\r\nb\r\n")
			f.put(t, "INBOX", dupGUID, "Subject: second\r\n\r\na\r\n")
			f.put(t, "Archive", dupGUID, "Subject: archived\r\n\r\na\r\n")
			code, lines, raw := f.deduplicate(t, false, "MAILBOX * ALL")
			if code != http.StatusOK || len(lines) != 1 {
				t.Fatalf("deduplicate: %d %s, want one line", code, raw)
			}
			if l := lines[0]; l.Mailbox != "INBOX" || l.Expunged != 1 || l.Failed != 0 || l.Error != "" || len(l.GUID) != 32 {
				t.Errorf("line %+v", l)
			}
			if s := subjects(t, f, "INBOX"); s != "first,other" {
				t.Errorf("INBOX holds %q, want the first copy and the other message", s)
			}
			if s := subjects(t, f, "Archive"); s != "archived" {
				t.Errorf("Archive holds %q, want its copy kept", s)
			}
			waitExpunges(t, f, 1)
		})
	}
}

// By Message-ID the header is read whatever its case and folding; a message
// with none is no copy of anything and stays.
func TestMessageDeduplicateByMessageID(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := newSaveFixture(t, driver)
			f.put(t, "INBOX", "", "Message-ID: <a@example.com>\r\nSubject: first\r\n\r\na\r\n")
			f.put(t, "INBOX", "", "Subject: bare1\r\n\r\nb\r\n")
			f.put(t, "INBOX", "", "message-id:\r\n <a@example.com>\r\nSubject: folded\r\n\r\nc\r\n")
			f.put(t, "INBOX", "", "Subject: bare2\r\n\r\nb\r\n")
			f.put(t, "INBOX", "", "Message-Id: <b@example.com>\r\nSubject: unique\r\n\r\nd\r\n")
			code, lines, raw := f.deduplicate(t, true, "MAILBOX INBOX ALL")
			if code != http.StatusOK || len(lines) != 1 || lines[0].Expunged != 1 || lines[0].Error != "" {
				t.Fatalf("deduplicate: %d %s", code, raw)
			}
			if s := subjects(t, f, "INBOX"); s != "first,bare1,bare2,unique" {
				t.Errorf("INBOX holds %q", s)
			}
		})
	}
}

// Only matches are compared: a copy outside the query stays, and so does the
// one inside it, with nothing to be a copy of.
func TestMessageDeduplicateComparesOnlyMatches(t *testing.T) {
	f := newSaveFixture(t, "maildir")
	f.put(t, "INBOX", "", "Message-ID: <a@example.com>\r\nSubject: old\r\n\r\na\r\n")
	f.put(t, "INBOX", "", "Message-ID: <a@example.com>\r\nSubject: new\r\n\r\na\r\n")
	code, lines, raw := f.deduplicate(t, true, "MAILBOX INBOX SUBJECT new")
	if code != http.StatusOK || len(lines) != 0 {
		t.Fatalf("deduplicate: %d %s, want no line", code, raw)
	}
	if s := subjects(t, f, "INBOX"); s != "old,new" {
		t.Errorf("INBOX holds %q, want both", s)
	}
}

// A key that cannot be read stops its folder there: the copies found before
// it go, the ones after stay, the line says why, and the next folder goes on.
func TestMessageDeduplicateStopsAFolderAtAnUnreadableKey(t *testing.T) {
	f := newSaveFixture(t, "sdbox")
	for _, s := range []string{"a1", "a2", "bad", "a3"} {
		f.put(t, "INBOX", "", "Message-ID: <a@example.com>\r\nSubject: "+s+"\r\n\r\na\r\n")
	}
	f.put(t, "Archive", "", "Message-ID: <a@example.com>\r\nSubject: b1\r\n\r\na\r\n")
	f.put(t, "Archive", "", "Message-ID: <a@example.com>\r\nSubject: b2\r\n\r\na\r\n")
	metas, _ := f.messages(t, "INBOX")
	badUID := metas[2].UID
	prev := dedupKeyFault
	dedupKeyFault = func(uid uint32) error {
		if uid == badUID {
			return errors.New("injected")
		}
		return nil
	}
	defer func() { dedupKeyFault = prev }()
	code, lines, raw := f.deduplicate(t, true, "MAILBOX * ALL")
	if code != http.StatusOK || len(lines) != 2 {
		t.Fatalf("deduplicate: %d %s, want two lines", code, raw)
	}
	if l := lines[0]; l.Mailbox != "INBOX" || l.Expunged != 1 || !strings.Contains(l.Error, "injected") {
		t.Errorf("INBOX line %+v, want one expunged and the error", l)
	}
	if l := lines[1]; l.Mailbox != "Archive" || l.Expunged != 1 || l.Error != "" {
		t.Errorf("Archive line %+v", l)
	}
	if s := subjects(t, f, "INBOX"); s != "a1,bad,a3" {
		t.Errorf("INBOX holds %q", s)
	}
}

// A message expunged between the search and its read has no key: the walk
// goes on past it, the later copy of another message goes, and the line
// carries no error.
func TestMessageDeduplicateSkipsAMessageExpungedMeanwhile(t *testing.T) {
	f := newSaveFixture(t, "maildir")
	f.put(t, "INBOX", "", "Message-ID: <a@example.com>\r\nSubject: a1\r\n\r\na\r\n")
	f.put(t, "INBOX", "", "Message-ID: <b@example.com>\r\nSubject: gone\r\n\r\nb\r\n")
	f.put(t, "INBOX", "", "Message-ID: <a@example.com>\r\nSubject: a2\r\n\r\na\r\n")
	metas, _ := f.messages(t, "INBOX")
	goneUID := metas[1].UID
	prev := dedupKeyFault
	dedupKeyFault = func(uid uint32) error {
		if uid == goneUID {
			return fmt.Errorf("read: %w", mailbox.ErrExpunged)
		}
		return nil
	}
	defer func() { dedupKeyFault = prev }()
	code, lines, raw := f.deduplicate(t, true, "MAILBOX INBOX ALL")
	if code != http.StatusOK || len(lines) != 1 {
		t.Fatalf("deduplicate: %d %s, want one line", code, raw)
	}
	if l := lines[0]; l.Expunged != 1 || l.Error != "" {
		t.Errorf("INBOX line %+v, want one expunged and no error", l)
	}
	if s := subjects(t, f, "INBOX"); s != "a1,gone" {
		t.Errorf("INBOX holds %q, want a1,gone", s)
	}
}

// A folder that cannot be opened is its line, and the walk goes on.
func TestMessageDeduplicateGoesOnPastAFolderThatFails(t *testing.T) {
	f := newSaveFixture(t, "maildir")
	f.put(t, "INBOX", dupGUID, "Subject: a\r\n\r\na\r\n")
	f.put(t, "INBOX", dupGUID, "Subject: b\r\n\r\na\r\n")
	f.put(t, "Archive", dupGUID, "Subject: c\r\n\r\na\r\n")
	prev := dedupFolderFault
	dedupFolderFault = func(name string) error {
		if name == "Archive" {
			return errors.New("injected")
		}
		return nil
	}
	defer func() { dedupFolderFault = prev }()
	_, lines, raw := f.deduplicate(t, false, "MAILBOX * ALL")
	if len(lines) != 2 || lines[0].Expunged != 1 || !strings.Contains(lines[1].Error, "injected") {
		t.Fatalf("lines %s", raw)
	}
}

// What the deduplication removed leaves the quota, as any expunge does.
func TestMessageDeduplicateGivesTheQuotaBack(t *testing.T) {
	f := newSaveFixture(t, "maildir", "*:bytes=350")
	body := "Message-ID: <q@example.com>\r\n\r\n" + strings.Repeat("x", 100) + "\r\n"
	f.put(t, "INBOX", "", body)
	f.put(t, "INBOX", "", body)
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("y", 100)); code != http.StatusInsufficientStorage {
		t.Fatalf("save before: %d %q, want 507", code, a.Error)
	}
	if code, lines, raw := f.deduplicate(t, true, "MAILBOX INBOX ALL"); code != http.StatusOK || len(lines) != 1 || lines[0].Expunged != 1 {
		t.Fatalf("deduplicate: %d %s", code, raw)
	}
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("y", 100)); code != http.StatusOK {
		t.Errorf("save after: %d %q, want the room it gave back", code, a.Error)
	}
}

func TestMessageDeduplicateRefusals(t *testing.T) {
	f := newSaveFixture(t, "maildir")
	if code, _, raw := f.deduplicate(t, false, "MAILBOX ("); code != http.StatusBadRequest {
		t.Errorf("bad query: %d %s, want 400", code, raw)
	}
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/deduplicate", "",
		map[string]any{"user": "nobody@example.com", "query": "ALL"})
	if code != http.StatusNotFound {
		t.Errorf("unknown user: %d %s, want 404", code, data)
	}
}

func waitExpunges(t *testing.T, f *saveFixture, want int) {
	t.Helper()
	for i := 0; i < 250; i++ {
		f.fts.mu.Lock()
		n := len(f.fts.expunges)
		f.fts.mu.Unlock()
		if n == want {
			return
		}
		if n > want {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.fts.mu.Lock()
	defer f.fts.mu.Unlock()
	t.Errorf("the index was told of %d expunges, want %d", len(f.fts.expunges), want)
}
