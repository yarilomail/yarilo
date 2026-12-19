package backendapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

// trashNS configures Trash as every user's, subscribed, with \Trash.
var trashNS = config.NamespaceConfig{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true,
	Mailboxes: map[string]config.NamespaceMailboxConfig{"Trash": {Auto: "subscribe", SpecialUse: `\Trash`}}}

// listed is what folder/list and subscriptions/list say of the user's folders.
type listed struct {
	Folders    []string          `json:"folders"`
	NotCreated []string          `json:"not_created"`
	SpecialUse map[string]string `json:"special_use"`
	Subscribed []string
}

func (f *saveFixture) listed(t *testing.T) listed {
	t.Helper()
	var l listed
	_, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/list", "", map[string]any{"user": newUser})
	if err := json.Unmarshal(data, &l); err != nil {
		t.Fatalf("folder/list %s: %v", data, err)
	}
	var s struct {
		Subscriptions []string `json:"subscriptions"`
	}
	_, data = doJSON(t, f.ts, http.MethodPost, "/api/backend/subscriptions/list", "", map[string]any{"user": newUser})
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("subscriptions/list %s: %v", data, err)
	}
	l.Subscribed = s.Subscriptions
	return l
}

// made says Trash is there, \Trash, subscribed, and no longer listed as not
// created.
func (l listed) made(t *testing.T, how string) {
	t.Helper()
	if !slices.Contains(l.Folders, "Trash") || slices.Contains(l.NotCreated, "Trash") ||
		l.SpecialUse["Trash"] != `\Trash` || !slices.Contains(l.Subscribed, "Trash") {
		t.Errorf("%s: folders %v, not created %v, special use %v, subscribed %v; want Trash made, \\Trash and subscribed",
			how, l.Folders, l.NotCreated, l.SpecialUse, l.Subscribed)
	}
}

// A copy, a move or a save into a configured mailbox not made yet makes it as
// a session's open does: there, with its special use, subscribed. A missing
// folder that is not configured stays missing.
func TestAWriteMakesAConfiguredFolder(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			for _, how := range []string{"save", "copy", "move"} {
				t.Run(how, func(t *testing.T) {
					f := newSaveFixtureNS(t, newCreateFixture(t, driver, lockstest.Server(t)()), nil, trashNS)
					if code, a := f.save(t, url.Values{}, "From: b@example.com\r\nSubject: s\r\n\r\nb\r\n"); code != http.StatusOK {
						t.Fatalf("save into INBOX: %d %+v", code, a)
					}
					if l := f.listed(t); !slices.Contains(l.NotCreated, "Trash") {
						t.Fatalf("setup: Trash is already made: %+v", l)
					}
					switch how {
					case "save":
						if code, a := f.save(t, url.Values{"folder": {"Trash"}}, "From: b@example.com\r\nSubject: t\r\n\r\nb\r\n"); code != http.StatusOK {
							t.Fatalf("save into Trash: %d %+v", code, a)
						}
					default:
						if code, lines, raw := f.copyMove(t, how, map[string]any{"destination": "Trash", "query": "MAILBOX INBOX ALL"}); code != http.StatusOK || len(lines) != 1 || lines[0].Error != "" {
							t.Fatalf("%s into Trash: %d %s", how, code, raw)
						}
					}
					f.listed(t).made(t, how)
					if n, _ := f.messages(t, "Trash"); len(n) != 1 {
						t.Errorf("Trash holds %d, want the one written", len(n))
					}
					if code, _, raw := f.copyMove(t, "copy", map[string]any{"destination": "Elsewhere", "query": "MAILBOX INBOX ALL"}); code != http.StatusNotFound {
						t.Errorf("copy into a folder not configured: %d %s, want 404", code, raw)
					}
					if code, a := f.save(t, url.Values{"folder": {"Elsewhere"}}, saveBody); code != http.StatusNotFound {
						t.Errorf("save into a folder not configured: %d %+v, want 404", code, a)
					}
				})
			}
		})
	}
}

// Trash deleted by an expunge with -d is made again by the next write into
// it, with its special use and subscription (the point left from #2931).
func TestATrashDeletedByExpungeIsMadeAgainWhole(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := newSaveFixtureNS(t, newCreateFixture(t, driver, lockstest.Server(t)()), nil, trashNS)
			if code, a := f.save(t, url.Values{"folder": {"Trash"}}, "From: b@example.com\r\nSubject: purge\r\n\r\np\r\n"); code != http.StatusOK {
				t.Fatalf("save into Trash: %d %+v", code, a)
			}
			f.listed(t).made(t, "the first save")
			if code, lines, raw := f.expunge(t, "MAILBOX Trash ALL", true); code != http.StatusOK || len(lines) != 1 || !lines[0].Deleted {
				t.Fatalf("expunge -d: %d %s", code, raw)
			}
			if l := f.listed(t); !slices.Contains(l.NotCreated, "Trash") || slices.Contains(l.Subscribed, "Trash") {
				t.Fatalf("after -d: %+v, want Trash not created and not subscribed", l)
			}
			if code, a := f.save(t, url.Values{"folder": {"Trash"}}, "From: b@example.com\r\nSubject: again\r\n\r\na\r\n"); code != http.StatusOK {
				t.Fatalf("save into Trash again: %d %+v", code, a)
			}
			f.listed(t).made(t, "the save after -d")
			if s := subjects(t, f, "Trash"); s != "again" {
				t.Errorf("Trash made again holds %q, want the new message only", s)
			}
		})
	}
}

// A move into INBOX of a user with no mail home yet makes the structure, as a
// save into INBOX does.
func TestAMoveIntoAFreshINBOXMakesTheStructure(t *testing.T) {
	f := newSaveFixture(t, "sdbox")
	f.addOther(t)
	if code, a := f.save(t, url.Values{"user": {otherUser}}, "From: o@example.com\r\nSubject: one\r\n\r\nb\r\n"); code != http.StatusOK {
		t.Fatalf("save for %s: %d %+v", otherUser, code, a)
	}
	if inbox, _ := f.structure(t); inbox {
		t.Fatal("setup: the destination user already has INBOX")
	}
	if code, lines, raw := f.copyMove(t, "move", map[string]any{"destination": "INBOX", "source_user": otherUser, "query": "MAILBOX INBOX ALL"}); code != http.StatusOK || len(lines) != 1 || lines[0].Moved != 1 {
		t.Fatalf("move: %d %s", code, raw)
	}
	if s := subjects(t, f, "INBOX"); !strings.Contains(s, "one") {
		t.Errorf("INBOX holds %q", s)
	}
}
