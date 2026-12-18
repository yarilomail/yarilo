package backendapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-message/textproto"

	"github.com/yarilomail/yarilo/v2/internal/imaptext"
	"github.com/yarilomail/yarilo/v2/internal/msgcache"
	"github.com/yarilomail/yarilo/v2/internal/pop3"
	"github.com/yarilomail/yarilo/v2/internal/preview"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The four messages of the search fixture, by folder.
const (
	searchPlain = "From: a@example.com\r\nTo: new@example.com\r\nSubject: one\r\nDate: Fri, 1 Mar 2024 09:00:00 +0000\r\n\r\nfirst\r\n"
	searchMIME  = "From: =?UTF-8?B?0J7Qu9C10LrRgdCw?= <o@example.com>\r\nTo: new@example.com\r\n" +
		"Subject: =?UTF-8?B?0L/RgNC40LLRltGC?=\r\nDate: Wed, 1 May 2024 09:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b1\r\n\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\ncaf=E9 au lait\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n0LTRj9C60YPRjg==\r\n" +
		"--b1\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\n\r\nAAEC\r\n--b1--\r\n"
	searchArchived = "From: a@example.com\r\nSubject: archived one\r\n\r\nkept\r\n"
	searchOld      = "From: b@example.com\r\nSubject: old\r\n\r\nolder\r\n"
	searchMIMEGUID = "0123456789abcdef0123456789abcdef"
)

var searchReceived = time.Date(2024, 5, 1, 9, 30, 0, 0, time.UTC)

// newSearchFixture is a backend API on driver holding the four messages:
// two in INBOX, one in Archive, one in Archive/Old.
func newSearchFixture(t *testing.T, driver string) *saveFixture {
	t.Helper()
	f := newSaveFixture(t, driver)
	f.ts.Close()
	resolver := &mailbox.Resolver{Root: strings.TrimSuffix(f.info.Home, "/example.com/new"), HomeTemplate: "%d/%n"}
	s := New(Options{
		Mailbox: mailbox.Validating(f.mb, mailbox.DefaultNameRules()), Index: file.New(), Resolver: resolver,
		AuthClient: spawnAuthMaster(t, f.udb), Locker: lockstest.Server(t)(),
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
		POP3UIDL:   pop3.UIDLSettings{Format: "%u.%v", Duplicates: "rename"},
	})
	f.ts = httptest.NewServer(s.Handler())
	t.Cleanup(f.ts.Close)

	for _, m := range []struct {
		folder, raw string
		q           url.Values
	}{
		{"INBOX", searchPlain, url.Values{"received": {"2024-03-01T09:30:00Z"}}},
		{"INBOX", searchMIME, url.Values{"received": {searchReceived.Format(time.RFC3339)}, "guid": {searchMIMEGUID}}},
		{"Archive", searchArchived, url.Values{}},
		{"Archive/Old", searchOld, url.Values{}},
	} {
		if m.folder != "INBOX" {
			if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": newUser, "folder": m.folder}); code != http.StatusOK && !strings.Contains(string(body), "exists") {
				t.Fatalf("create %s: %d %s", m.folder, code, body)
			}
		}
		m.q.Set("folder", m.folder)
		if code, a := f.save(t, m.q, m.raw); code != http.StatusOK {
			t.Fatalf("save into %s: %d %+v", m.folder, code, a)
		}
	}
	return f
}

// search runs a query and returns the status and the lines of the answer.
func (f *saveFixture) search(t *testing.T, query string, fields ...string) (int, []map[string]any) {
	t.Helper()
	body := map[string]any{"user": newUser, "query": query}
	if len(fields) > 0 {
		body["fields"] = fields
	}
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/search", "", body)
	var lines []map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var l map[string]any
		if err := dec.Decode(&l); err != nil {
			if err != io.EOF {
				t.Fatalf("answer %q: %v", data, err)
			}
			break
		}
		lines = append(lines, l)
	}
	return code, lines
}

func folderUIDs(lines []map[string]any) string {
	var out []string
	for _, l := range lines {
		out = append(out, fmt.Sprintf("%v:%v", l["mailbox"], l["uid"]))
	}
	return strings.Join(out, " ")
}

// The walk covers the folders the query can match, INBOX first, and the
// folder keys choose them: by name, by pattern, under NOT and OR.
func TestMessageSearchWalksTheFolders(t *testing.T) {
	for driver := range createDrivers {
		t.Run(driver, func(t *testing.T) {
			f := newSearchFixture(t, driver)
			code, lines := f.search(t, "ALL")
			if code != http.StatusOK || len(lines) != 4 {
				t.Fatalf("ALL: %d, %d lines %v", code, len(lines), lines)
			}
			for _, l := range lines {
				if len(l) != 2 || len(fmt.Sprint(l["mailbox-guid"])) != 32 || l["uid"] == nil {
					t.Fatalf("a search line is %v, want mailbox-guid and uid", l)
				}
			}
			for _, tc := range []struct{ q, want string }{
				{"ALL", "INBOX:1 INBOX:2 Archive:1 Archive/Old:1"},
				{"SUBJECT one", "INBOX:1 Archive:1"},
				{"MAILBOX Archive*", "Archive:1 Archive/Old:1"},
				{"MAILBOX Archive/%", "Archive/Old:1"},
				{"NOT MAILBOX INBOX", "Archive:1 Archive/Old:1"},
				{"MAILBOX INBOX OR MAILBOX Archive/Old", "INBOX:1 INBOX:2 Archive/Old:1"},
				{"MAILBOX INBOX SINCE 2024-04-01", "INBOX:2"},
				{"GUID " + searchMIMEGUID, "INBOX:2"},
				{"MAILBOX Sent", ""},
			} {
				code, lines := f.search(t, tc.q, "mailbox", "uid")
				if got := folderUIDs(lines); code != http.StatusOK || got != tc.want {
					t.Errorf("%q: %d %q, want %q", tc.q, code, got, tc.want)
				}
			}
		})
	}
}

// Each field answers what the message holds, by the code IMAP FETCH and POP3
// read it with.
func TestMessageSearchFields(t *testing.T) {
	all := []string{"user", "mailbox", "mailbox-guid", "seq", "uid", "guid", "flags", "modseq", "hdr", "body", "text",
		"text.utf8", "body.snippet", "body.preview", "size.physical", "size.virtual", "date.received", "date.sent",
		"date.saved", "date.received.unixtime", "date.sent.unixtime", "date.saved.unixtime",
		"imap.envelope", "imap.body", "imap.bodystructure", "pop3.uidl"}
	for driver := range createDrivers {
		t.Run(driver, func(t *testing.T) {
			f := newSearchFixture(t, driver)
			code, lines := f.search(t, "GUID "+searchMIMEGUID, all...)
			if code != http.StatusOK || len(lines) != 1 {
				t.Fatalf("%d %v", code, lines)
			}
			l := lines[0]
			metas, _ := f.messages(t, "INBOX")
			m := metas[1]
			_, guidLines := f.search(t, "MAILBOX INBOX UID 2")
			b64 := func(k string) string {
				b, err := base64.StdEncoding.DecodeString(fmt.Sprint(l[k]))
				if err != nil {
					t.Fatalf("%s: %v", k, err)
				}
				return string(b)
			}
			hdr, _ := textproto.ReadHeader(bufio.NewReader(strings.NewReader(searchMIME)))
			bs, _ := imaptext.WriteBodyStructure(imaptext.Canonical(imapserver.ExtractBodyStructure(strings.NewReader(searchMIME))), true)
			body, _ := imaptext.WriteBodyStructure(imaptext.Canonical(imapserver.ExtractBodyStructure(strings.NewReader(searchMIME))), false)
			snippet, _ := preview.Generate(strings.NewReader(searchMIME))
			split := strings.Index(searchMIME, "\r\n\r\n") + 4
			want := map[string]any{
				"user": newUser, "mailbox": "INBOX", "mailbox-guid": guidLines[0]["mailbox-guid"],
				"seq": float64(2), "uid": float64(m.UID), "guid": searchMIMEGUID, "flags": "",
				"modseq": float64(m.ModSeq), "size.physical": float64(m.Size), "size.virtual": float64(m.RFC822Size()),
				"date.received": "2024-05-01 09:30:00", "date.received.unixtime": float64(searchReceived.Unix()),
				"date.sent": "2024-05-01 09:00:00", "date.sent.unixtime": float64(time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC).Unix()),
				"imap.envelope": msgcache.EnvelopeTextOf(hdr), "imap.bodystructure": bs, "imap.body": body,
				"body.snippet": snippet, "body.preview": snippet,
				"pop3.uidl": fmt.Sprintf("%d.%d", m.UID, uidValidityOf(t, f, "INBOX")),
			}
			for k, v := range want {
				if l[k] != v {
					t.Errorf("%s = %#v, want %#v", k, l[k], v)
				}
			}
			if b64("text") != searchMIME || b64("hdr") != searchMIME[:split] || b64("body") != searchMIME[split:] {
				t.Errorf("text, hdr and body are not the message's bytes: %q | %q", b64("hdr"), b64("body"))
			}
			utf := fmt.Sprint(l["text.utf8"])
			for _, s := range []string{"Subject: привіт\n", "From: Олекса <o@example.com>\n", "café au lait", "дякую", "Content-Type: application/octet-stream"} {
				if !strings.Contains(utf, s) {
					t.Errorf("text.utf8 lacks %q:\n%s", s, utf)
				}
			}
			if strings.Contains(utf, "0LTRj9C60YPRjg") || strings.Contains(utf, "AAEC") {
				t.Errorf("text.utf8 carries an encoded body:\n%s", utf)
			}
			// mdbox keeps a save date in the record; elsewhere it is the
			// received date.
			saved := fmt.Sprint(l["date.saved"])
			if driver == "mdbox" {
				if m.SaveDate == 0 || saved != time.Unix(int64(m.SaveDate), 0).UTC().Format(searchDateLayout) {
					t.Errorf("mdbox date.saved = %s, record %d", saved, m.SaveDate)
				}
			} else if saved != "2024-05-01 09:30:00" {
				t.Errorf("date.saved = %s, want the received date", saved)
			}

			// POP3 serves INBOX alone: a message elsewhere has no UIDL.
			if _, lines := f.search(t, "MAILBOX Archive", "pop3.uidl"); len(lines) != 1 || lines[0]["pop3.uidl"] != "" {
				t.Errorf("pop3.uidl outside INBOX: %v", lines)
			}
		})
	}
}

func uidValidityOf(t *testing.T, f *saveFixture, folder string) uint32 {
	t.Helper()
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	fo, err := idx.OpenFolder(folder, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fo.UIDValidity
}

// A query or field the route cannot answer is refused before anything is
// read, naming it.
func TestMessageSearchRefusals(t *testing.T) {
	f := newSearchFixture(t, "sdbox")
	for _, tc := range []struct {
		user, query string
		fields      []string
		code        int
		says        string
	}{
		{newUser, "FOO", nil, http.StatusBadRequest, `unknown search key \"FOO\"`},
		{newUser, "", nil, http.StatusBadRequest, "empty"},
		{newUser, "ALL", []string{"pop3.order"}, http.StatusBadRequest, "POP3 order"},
		{newUser, "ALL", []string{"mime.parts"}, http.StatusBadRequest, "storage records"},
		{newUser, "ALL", []string{"refcount"}, http.StatusBadRequest, "storage records"},
		{newUser, "ALL", []string{"storageid"}, http.StatusBadRequest, "storage records"},
		{newUser, "ALL", []string{"uid", "bogus"}, http.StatusBadRequest, `unknown field \"bogus\"`},
		{"nobody@example.com", "ALL", nil, http.StatusNotFound, "not found"},
	} {
		body := map[string]any{"user": tc.user, "query": tc.query}
		if tc.fields != nil {
			body["fields"] = tc.fields
		}
		code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/search", "", body)
		if code != tc.code || !strings.Contains(string(data), tc.says) {
			t.Errorf("%s %q %v: %d %s, want %d saying %q", tc.user, tc.query, tc.fields, code, data, tc.code, tc.says)
		}
	}
}

// A message that cannot be read is an error line under the 200 already sent,
// and the walk goes on to the others. On sdbox: a maildir reconcile drops a
// vanished file from the folder, so there it is no message at all.
func TestMessageSearchAnUnreadableMessageIsALine(t *testing.T) {
	f := newSearchFixture(t, "sdbox")
	metas, _ := f.messages(t, "INBOX")
	store := f.mb.OpenUser(f.info)
	name, err := mailboxbase.MessagePath(store, "INBOX", metas[0])
	store.Close() //nolint:errcheck
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	_ = filepath.Walk(f.info.Home, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() && fi.Name() == filepath.Base(name) && strings.Contains(p, "INBOX") {
			found = append(found, p)
		}
		return nil
	})
	if len(found) != 1 {
		t.Fatalf("the file %s is not found once under %s: %v", name, f.info.Home, found)
	}
	if err := os.Remove(found[0]); err != nil {
		t.Fatal(err)
	}
	code, lines := f.search(t, "ALL", "mailbox", "uid", "text")
	if code != http.StatusOK || len(lines) != 4 {
		t.Fatalf("%d, %d lines: %v", code, len(lines), lines)
	}
	if lines[0]["error"] == nil || lines[0]["mailbox"] != "INBOX" || lines[0]["uid"] != float64(metas[0].UID) {
		t.Fatalf("the first line is %v, want the error naming INBOX and uid %d", lines[0], metas[0].UID)
	}
	if got := folderUIDs(lines[1:]); got != "INBOX:2 Archive:1 Archive/Old:1" {
		t.Fatalf("after the error the walk answered %q", got)
	}
	// A key that reads the message meets the same file: the same line.
	_, lines = f.search(t, "BODY kept", "mailbox", "uid")
	if len(lines) != 2 || lines[0]["error"] == nil || lines[0]["uid"] != float64(metas[0].UID) || folderUIDs(lines[1:]) != "Archive:1" {
		t.Fatalf("BODY over the unreadable message: %v", lines)
	}
}

// The answer is a stream: a folder's matches reach the client before the next
// folder is walked, and a client that hangs up ends the walk.
func TestMessageSearchStreamsAndStopsWhenTheClientGoes(t *testing.T) {
	f := newSearchFixture(t, "sdbox")
	firstRead := make(chan struct{})
	type visit struct {
		name      string
		cancelled bool
	}
	visits := make(chan visit, 8)
	old := beforeSearchFolder
	t.Cleanup(func() { beforeSearchFolder = old })
	beforeSearchFolder = func(ctx context.Context, name string) {
		if name != "Archive" {
			visits <- visit{name: name}
			return
		}
		select {
		case <-firstRead:
		case <-time.After(5 * time.Second):
			visits <- visit{name: name + " (INBOX's lines never reached the client)"}
			return
		}
		select {
		case <-ctx.Done():
			visits <- visit{name: name, cancelled: true}
		case <-time.After(5 * time.Second):
			visits <- visit{name: name}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, _ := json.Marshal(map[string]any{"user": newUser, "query": "ALL"})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, f.ts.URL+"/api/backend/message/search", bytes.NewReader(b))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-ndjson" {
		t.Errorf("Content-Type %q", ct)
	}
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatalf("the first line: %v", err)
	}
	close(firstRead)
	cancel()
	resp.Body.Close() //nolint:errcheck

	var seen []string
	deadline := time.After(10 * time.Second)
	for len(seen) < 2 {
		select {
		case v := <-visits:
			if v.name == "Archive" && !v.cancelled {
				t.Fatal("the walk went on after the client hung up")
			}
			seen = append(seen, v.name)
		case <-deadline:
			t.Fatalf("visits %v", seen)
		}
	}
	sort.Strings(seen)
	if strings.Join(seen, ",") != "Archive,INBOX" {
		t.Fatalf("folders walked: %v, want INBOX, then Archive cut short", seen)
	}
	select {
	case v := <-visits:
		t.Fatalf("the walk reached %s after the client hung up", v.name)
	case <-time.After(200 * time.Millisecond):
	}
}
