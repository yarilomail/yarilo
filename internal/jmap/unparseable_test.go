package jmap

import (
	"encoding/hex"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// brokenMessage carries the doubled CR that made the live gate fail (#1001).
// Malformed headers are ordinary in real mail - spam, broken MUAs, truncated
// delivery - so this is not an exotic input.
const brokenMessage = "From: Alice <alice@example.com>\r\n" +
	"\r\rSubject: broken\r\n" +
	"\r\n" +
	"body\r\n"

// A message that cannot be parsed exists. Reporting it as notFound left a
// client unable to reconcile its own view: query listed it, download served it,
// IMAP showed it, and Email/get said it was not there.
func TestUnparseableMessageIsNotReportedAsMissing(t *testing.T) {
	s, id := storedServerWithMessage(t, brokenMessage, 0)

	// The property set must not decide whether the message exists.
	tests := []struct {
		name, properties string
	}{
		{"index-only properties", `,"properties":["id","size"]`},
		// size is named here because a response carries what was asked for and
		// nothing else (RFC 8620 §5.1); the subject is what makes this case
		// header-derived.
		{"header-derived property", `,"properties":["id","size","subject"]`},
		{"body values", `,"fetchTextBodyValues":true`},
		{"default property set", ``},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := emailGet(t, s, `{"accountId":"`+testAccount+`","ids":["`+id+`"]`+tt.properties+`}`)
			if notFound, _ := got["notFound"].([]any); len(notFound) != 0 {
				t.Fatalf("notFound = %v - the message exists, it just cannot be parsed", notFound)
			}
			email := firstEmail(t, got)
			if email["id"] != id {
				t.Errorf("id = %v, want %s", email["id"], id)
			}
			// The index-derived half is trustworthy and must be present.
			if email["size"] == nil || email["size"] == float64(0) {
				t.Errorf("size = %v, want the indexed size", email["size"])
			}
		})
	}
}

// The acceptance criterion: the three methods agree the message exists.
func TestUnparseableMessageIsConsistentAcrossMethods(t *testing.T) {
	s, id := storedServerWithMessage(t, brokenMessage, 0)

	ids := idsOf(t, emailQuery(t, s, `{"accountId":"`+testAccount+`"}`))
	if len(ids) != 1 || ids[0] != id {
		t.Fatalf("Email/query returned %v, want [%s]", ids, id)
	}

	got := emailGet(t, s, `{"accountId":"`+testAccount+`","ids":["`+id+`"],"properties":["id","subject"]}`)
	if notFound, _ := got["notFound"].([]any); len(notFound) != 0 {
		t.Fatalf("Email/get says notFound while Email/query lists it: %v", notFound)
	}

	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, downloadRequest("/jmap/download/"+testAccount+"/"+id+"/m.eml"))
	if w.Code != http.StatusOK {
		t.Fatalf("download status = %d, want 200 - it serves the bytes the other two describe", w.Code)
	}
}

// A message that is there and cannot be read: JMAP cannot fail one object of
// a get without failing the call, so Email/get answers it notFound, counted;
// the download, one object, answers 500 (reviewer, 2026-12-06).
func TestAnUnreadableMessageIsNotFoundAndCounted(t *testing.T) {
	s, id, home := storedServerWithMessageAt(t, richMessage, 0)
	unreadableMailFiles(t, home)

	before := testutil.ToFloat64(metricUnreadable.WithLabelValues("Email/get", "unreadable"))
	got := emailGet(t, s, `{"accountId":"`+testAccount+`","ids":["`+id+`"],"properties":["id","subject"]}`)
	if notFound, _ := got["notFound"].([]any); len(notFound) != 1 {
		t.Errorf("notFound = %v, want the id", notFound)
	}
	if d := testutil.ToFloat64(metricUnreadable.WithLabelValues("Email/get", "unreadable")) - before; d != 1 {
		t.Errorf("%v unreadable messages counted, want 1", d)
	}

	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, downloadRequest("/jmap/download/"+testAccount+"/"+id+"/m.eml"))
	if w.Code != http.StatusInternalServerError {
		t.Errorf("download status = %d, want 500", w.Code)
	}
}

// A message whose file is gone is absent, and both answers say so.
func TestAGoneMessageIsNotFound(t *testing.T) {
	s, id, home := storedServerWithMessageAt(t, richMessage, 0)
	goneMailFiles(t, home)

	got := emailGet(t, s, `{"accountId":"`+testAccount+`","ids":["`+id+`"],"properties":["id","subject"]}`)
	if notFound, _ := got["notFound"].([]any); len(notFound) != 1 {
		t.Errorf("notFound = %v, want the id", notFound)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, downloadRequest("/jmap/download/"+testAccount+"/"+id+"/m.eml"))
	if w.Code != http.StatusNotFound {
		t.Errorf("download status = %d, want 404", w.Code)
	}
}

// A page of a folder with one message that cannot be read: the others answer,
// the unreadable one is notFound (reviewer, 2026-12-06).
func TestOneUnreadableMessageDoesNotHideThePage(t *testing.T) {
	home := t.TempDir()
	info := &mailbox.UserInfo{Username: testUser, Home: home, Separator: "/"}
	locker := &testLocker{}
	bad := seedMessageAs(t, info, locker, "Subject: bad one\r\n\r\nx\r\n", 1)
	good := seedMessageAs(t, info, locker, "Subject: good one\r\n\r\ny\r\n", 2)
	s := New(Options{
		Trust:  ResolveTrust(false, true, []*net.IPNet{mustCIDR(t, "192.0.2.0/24")}),
		Limits: testLimits(),
		Storage: &Storage{
			Mailbox:     maildir.New(),
			Index:       file.New(file.WithLocker(locker)),
			ResolveUser: func(string) (*mailbox.UserInfo, error) { return info, nil },
			Locker:      locker,
		},
	})
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(p, "/cur/") {
			if b, _ := os.ReadFile(p); strings.Contains(string(b), "bad one") {
				return os.Chmod(p, 0)
			}
		}
		return nil
	})
	badID, goodID := hex.EncodeToString(bad[:]), hex.EncodeToString(good[:])
	got := emailGet(t, s, `{"accountId":"`+testAccount+`","ids":["`+badID+`","`+goodID+`"],"properties":["id","subject"]}`)
	list, _ := got["list"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["subject"] != "good one" {
		t.Fatalf("list = %v, want the readable message", list)
	}
	if notFound, _ := got["notFound"].([]any); len(notFound) != 1 || notFound[0] != badID {
		t.Fatalf("notFound = %v, want the unreadable one", notFound)
	}
}

// A message expunged during the read is ordinary: Debug, with the counter
// keeping it; one the server cannot read is Warn.
func TestUnreadableLevel(t *testing.T) {
	if got := unreadableLevel("gone"); got != slog.LevelDebug {
		t.Fatalf("gone: %v", got)
	}
	if got := unreadableLevel("unreadable"); got != slog.LevelWarn {
		t.Fatalf("unreadable: %v", got)
	}
}
