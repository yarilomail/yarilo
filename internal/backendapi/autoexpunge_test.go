package backendapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
)

func runAutoexpunge(t *testing.T, f *saveFixture, user string) (int, autoexpungeAnswer, string) {
	t.Helper()
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/autoexpunge/run", "", map[string]any{"user": user})
	var a autoexpungeAnswer
	if code == http.StatusOK {
		if err := json.Unmarshal(data, &a); err != nil {
			t.Fatalf("answer %s: %v", data, err)
		}
	}
	return code, a, string(data)
}

// The command runs the user's rules as a session's end does and says what each
// folder lost; a second run finds nothing to do, on every store.
func TestTheCommandRunsAUsersRules(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			ns := config.NamespaceConfig{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true,
				Mailboxes: map[string]config.NamespaceMailboxConfig{"Junk": {Auto: "subscribe", AutoexpungeMaxMails: 1}}}
			f := newSaveFixtureNS(t, newCreateFixture(t, driver, lockstest.Server(t)()), nil, ns)
			if code, a, body := runAutoexpunge(t, f, newUser); code != http.StatusOK || !a.NoHome || a.Expunged != 0 {
				t.Fatalf("an account with no mail home answered %d %+v %s", code, a, body)
			}
			for range 3 {
				if code, a := f.save(t, url.Values{"folder": {"Junk"}}, "From: a@example.com\r\nSubject: j\r\n\r\nj\r\n"); code != http.StatusOK {
					t.Fatalf("save: %d %+v", code, a)
				}
			}
			code, a, body := runAutoexpunge(t, f, newUser)
			if code != http.StatusOK || a.Rules != 1 || a.Expunged != 2 || a.Busy || a.NoHome || len(a.Folders) != 1 {
				t.Fatalf("the run answered %d %s", code, body)
			}
			if l := a.Folders[0]; l.Namespace != "personal" || l.Folder != "Junk" || l.ByCount != 2 || l.ByAge != 0 || l.Error != "" {
				t.Errorf("the folder line is %+v", l)
			}
			if _, again, body := runAutoexpunge(t, f, newUser); again.Expunged != 0 || len(again.Folders) != 0 {
				t.Errorf("a second run answered %s", body)
			}
		})
	}
}

// With no rule anywhere the answer says so; a user the userdb does not know is
// not found, and a request with no user is refused.
func TestTheCommandWithNoRuleOrNoUser(t *testing.T) {
	f := newSaveFixture(t, "maildir")
	if code, a := f.save(t, url.Values{"folder": {"INBOX"}}, "From: a@example.com\r\n\r\nx\r\n"); code != http.StatusOK {
		t.Fatalf("save: %d %+v", code, a)
	}
	if code, a, body := runAutoexpunge(t, f, newUser); code != http.StatusOK || a.Rules != 0 || a.Expunged != 0 {
		t.Errorf("no rule answered %d %s", code, body)
	}
	if code, _, body := runAutoexpunge(t, f, "nobody@example.com"); code != http.StatusNotFound {
		t.Errorf("an unknown user answered %d %s", code, body)
	}
	if code, _, body := runAutoexpunge(t, f, ""); code != http.StatusBadRequest {
		t.Errorf("no user answered %d %s", code, body)
	}
}
