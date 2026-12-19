package backendapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const otherUser = "other@example.com"

type copyMoveAnswer struct {
	Mailbox string `json:"mailbox"`
	GUID    string `json:"mailbox-guid"`
	Copied  int    `json:"copied"`
	Moved   int    `json:"moved"`
	Failed  int    `json:"failed"`
	Error   string `json:"error"`
}

func (f *saveFixture) copyMove(t *testing.T, verb string, body map[string]any) (int, []copyMoveAnswer, string) {
	t.Helper()
	if body["user"] == nil {
		body["user"] = newUser
	}
	code, data := doJSON(t, f.ts, http.MethodPost, "/api/backend/message/"+verb, "", body)
	if code != http.StatusOK {
		return code, nil, string(data)
	}
	var lines []copyMoveAnswer
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var l copyMoveAnswer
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

func (f *saveFixture) mkdir(t *testing.T, user, folder string) {
	t.Helper()
	if code, body := doJSON(t, f.ts, http.MethodPost, "/api/backend/folder/create", "", map[string]any{"user": user, "folder": folder}); code != http.StatusOK {
		t.Fatalf("create %s for %s: %d %s", folder, user, code, body)
	}
}

// addOther gives the userdb a second user beside newUser and answers its
// identity, with INBOX made.
func (f *saveFixture) addOther(t *testing.T) *mailbox.UserInfo {
	t.Helper()
	home := filepath.Join(filepath.Dir(f.info.Home), "other")
	f.udb.users[otherUser] = &protocol.UserInfo{Username: otherUser, Home: home}
	info, err := (&mailbox.Resolver{Root: filepath.Dir(filepath.Dir(f.info.Home)), HomeTemplate: "%d/%n"}).UserInfo(otherUser, home)
	if err != nil {
		t.Fatal(err)
	}
	if code, body := f.create(t, otherUser); code != http.StatusOK {
		t.Fatalf("create %s: %d %s", otherUser, code, body)
	}
	return info
}

// held is what a folder of info's index holds: one "subject flags keywords"
// per message, and the GUIDs and received dates.
func held(t *testing.T, f *saveFixture, info *mailbox.UserInfo, folder string) ([]string, []*mailbox.MessageMeta) {
	t.Helper()
	store := f.mb.OpenUser(info)
	defer store.Close() //nolint:errcheck
	idx := file.New().OpenUser(info)
	defer idx.Close() //nolint:errcheck
	box := mailboxbase.Open(store, idx)
	fo, err := box.Folder(folder, 0)
	if err != nil {
		t.Fatal(err)
	}
	metas, err := box.Messages(fo.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range metas {
		rc, err := box.OpenMessage(folder, m)
		if err != nil {
			t.Fatalf("%s uid %d: %v", folder, m.UID, err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		subject := ""
		for _, l := range strings.Split(string(b), "\r\n") {
			if s, ok := strings.CutPrefix(l, "Subject: "); ok {
				subject = s
			}
		}
		out = append(out, subject)
	}
	return out, metas
}

// A copy takes the matches of every folder but the destination, and keeps
// each message's GUID, flags, keywords and received date; the sources stay.
func TestMessageCopyByQuery(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := expungeFixture(t, driver)
			f.mkdir(t, newUser, "Kept")
			// One match already in the destination: it is not a source.
			if code, a := f.save(t, url.Values{"folder": {"Kept"}}, "From: b@example.com\r\nSubject: purge\r\n\r\np\r\n"); code != http.StatusOK {
				t.Fatalf("save into Kept: %d %+v", code, a)
			}
			_, srcMetas := held(t, f, f.info, "Archive")
			code, lines, raw := f.copyMove(t, "copy", map[string]any{"destination": "Kept", "query": "MAILBOX * SUBJECT purge"})
			if code != http.StatusOK {
				t.Fatalf("copy: %d %s", code, raw)
			}
			var got []string
			for _, l := range lines {
				if l.Error != "" || l.Failed != 0 || l.GUID == "" {
					t.Errorf("line %+v", l)
				}
				got = append(got, l.Mailbox+":"+strings.Repeat("c", l.Copied))
			}
			if strings.Join(got, " ") != "INBOX:c Archive:c Archive/Old:c" {
				t.Errorf("lines %v, want one copy from each of INBOX, Archive and Archive/Old, none from Kept", got)
			}
			kept, metas := held(t, f, f.info, "Kept")
			if strings.Join(kept, ",") != "purge,purge,purge,purge" {
				t.Errorf("Kept holds %v, want its own and three copies", kept)
			}
			if !slices.ContainsFunc(metas, func(m *mailbox.MessageMeta) bool {
				return m.GUID == srcMetas[0].GUID && m.InternalDate.Equal(srcMetas[0].InternalDate)
			}) {
				t.Errorf("no copy kept Archive's GUID %x and received date", srcMetas[0].GUID)
			}
			if s := subjects(t, f, "INBOX"); s != "keep,purge" {
				t.Errorf("the copy took from INBOX: %q", s)
			}
		})
	}
}

// A move takes the matches out of their folders into the destination, under
// the expunge rules; what does not match stays.
func TestMessageMoveByQuery(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := expungeFixture(t, driver)
			f.mkdir(t, newUser, "Kept")
			code, lines, raw := f.copyMove(t, "move", map[string]any{"destination": "Kept", "query": "MAILBOX * SUBJECT purge"})
			if code != http.StatusOK || len(lines) != 3 {
				t.Fatalf("move: %d %s", code, raw)
			}
			for _, l := range lines {
				if l.Moved != 1 || l.Failed != 0 || l.Error != "" {
					t.Errorf("line %+v, want one moved", l)
				}
			}
			if s := subjects(t, f, "Kept"); s != "purge,purge,purge" {
				t.Errorf("Kept holds %q", s)
			}
			for folder, want := range map[string]string{"INBOX": "keep", "Archive": "", "Archive/Old": ""} {
				if s := subjects(t, f, folder); s != want {
					t.Errorf("%s holds %q after the move, want %q", folder, s, want)
				}
			}
		})
	}
}

// A move removes what it takes, so a query the expunge refuses is refused;
// a copy of the same query is not.
func TestMessageMoveIsHeldToTheExpungeRules(t *testing.T) {
	f := expungeFixture(t, "maildir")
	f.mkdir(t, newUser, "Kept")
	for _, q := range []string{"SUBJECT purge", "MAILBOX INBOX", "MAILBOX INBOX OLDESTONLY"} {
		if code, _, raw := f.copyMove(t, "move", map[string]any{"destination": "Kept", "query": q}); code != http.StatusBadRequest {
			t.Errorf("move %q: %d %s, want 400", q, code, raw)
		}
	}
	if n, _ := f.messages(t, "INBOX"); len(n) != 2 {
		t.Errorf("a refused move took something: INBOX holds %d", len(n))
	}
	if code, lines, raw := f.copyMove(t, "copy", map[string]any{"destination": "Kept", "query": "SUBJECT purge"}); code != http.StatusOK || len(lines) != 3 {
		t.Errorf("copy without a folder key: %d %s, want the three matches copied", code, raw)
	}
}

// The destination must exist, and the users must be known.
func TestMessageCopyRefusals(t *testing.T) {
	f := expungeFixture(t, "maildir")
	for _, tc := range []struct {
		body map[string]any
		want int
	}{
		{map[string]any{"destination": "Nowhere", "query": "ALL"}, http.StatusNotFound},
		{map[string]any{"destination": "", "query": "ALL"}, http.StatusBadRequest},
		{map[string]any{"destination": "INBOX", "query": "ALL ("}, http.StatusBadRequest},
		{map[string]any{"user": "nobody@example.com", "destination": "INBOX", "query": "ALL"}, http.StatusNotFound},
		{map[string]any{"destination": "INBOX", "source_user": "nobody@example.com", "query": "ALL"}, http.StatusNotFound},
	} {
		if code, _, raw := f.copyMove(t, "copy", tc.body); code != tc.want {
			t.Errorf("%v: %d %s, want %d", tc.body, code, raw, tc.want)
		}
	}
	if s := subjects(t, f, "INBOX"); s != "keep,purge" {
		t.Errorf("a refused copy changed INBOX: %q", s)
	}
}

// With source_user the messages come from another user's folders: a copy
// leaves them there, a move takes them out of that user's store.
func TestMessageCopyAndMoveFromAnotherUser(t *testing.T) {
	for _, driver := range []string{"maildir", "sdbox", "mdbox"} {
		t.Run(driver, func(t *testing.T) {
			f := newSaveFixture(t, driver)
			if code, body := f.create(t, newUser); code != http.StatusOK {
				t.Fatalf("create %s: %d %s", newUser, code, body)
			}
			other := f.addOther(t)
			for _, s := range []string{"one", "two"} {
				if code, a := f.save(t, url.Values{"user": {otherUser}}, "From: o@example.com\r\nSubject: "+s+"\r\n\r\nb\r\n"); code != http.StatusOK {
					t.Fatalf("save for %s: %d %+v", otherUser, code, a)
				}
			}
			f.mkdir(t, newUser, "From other")
			if code, lines, raw := f.copyMove(t, "copy", map[string]any{"destination": "From other", "source_user": otherUser, "query": "MAILBOX INBOX SUBJECT one"}); code != http.StatusOK || len(lines) != 1 || lines[0].Copied != 1 {
				t.Fatalf("copy: %d %s", code, raw)
			}
			if code, lines, raw := f.copyMove(t, "move", map[string]any{"destination": "From other", "source_user": otherUser, "query": "MAILBOX INBOX SUBJECT two"}); code != http.StatusOK || len(lines) != 1 || lines[0].Moved != 1 {
				t.Fatalf("move: %d %s", code, raw)
			}
			if got, _ := held(t, f, f.info, "From other"); strings.Join(got, ",") != "one,two" {
				t.Errorf("%s's folder holds %v, want the copy and the moved message", newUser, got)
			}
			if got, _ := held(t, f, other, "INBOX"); strings.Join(got, ",") != "one" {
				t.Errorf("%s's INBOX holds %v, want the copied message only", otherUser, got)
			}
		})
	}
}

// One count for a folder's batch: a copy the destination's quota cannot hold
// is the folder's line, with nothing copied.
func TestMessageCopyOverQuotaCopiesNothing(t *testing.T) {
	f := newSaveFixture(t, "maildir", "*:bytes=300")
	big := "From: b@example.com\r\nSubject: big\r\n\r\n" + strings.Repeat("x", 100) + "\r\n"
	for range 2 {
		if code, a := f.save(t, url.Values{}, big); code != http.StatusOK {
			t.Fatalf("save: %d %q", code, a.Error)
		}
	}
	f.mkdir(t, newUser, "Kept")
	code, lines, raw := f.copyMove(t, "copy", map[string]any{"destination": "Kept", "query": "MAILBOX INBOX ALL"})
	if code != http.StatusOK || len(lines) != 1 {
		t.Fatalf("copy: %d %s", code, raw)
	}
	if l := lines[0]; l.Copied != 0 || l.Failed != 2 || !strings.Contains(strings.ToLower(l.Error), "quota") {
		t.Errorf("line %+v, want nothing copied, both failed, and the quota named", l)
	}
	if n, _ := f.messages(t, "Kept"); len(n) != 0 {
		t.Errorf("Kept holds %d after a refused batch", len(n))
	}
}

// A moved message is saved into the destination now: SAVEDBEFORE does not
// find it there by the date its source was saved.
func TestMessageMoveSavesAnew(t *testing.T) {
	for driver := range createDrivers {
		t.Run(driver, func(t *testing.T) {
			f := newSearchFixture(t, driver)
			f.mkdir(t, newUser, "Trash")
			store := f.mb.OpenUser(f.info)
			idx := file.New().OpenUser(f.info)
			box := mailboxbase.Open(store, idx)
			src, err := box.Folder("INBOX", 0)
			if err != nil {
				t.Fatal(err)
			}
			msgs, err := box.Messages(src.ID, mailbox.SeqSet{{From: 1, To: 1}})
			if err != nil || len(msgs) != 1 {
				t.Fatalf("INBOX uid 1: %v %v", msgs, err)
			}
			old := uint32(time.Date(2024, 3, 2, 0, 0, 0, 0, time.UTC).Unix())
			m := msgs[0]
			if _, err := idx.(mailbox.TailRepairer).RepairRecordTails(src.ID, map[uint32]mailbox.RecordTail{
				m.UID: {MapUID: m.MapUID, SaveDate: old, VSize: m.VSize, GUID: m.GUID},
			}); err != nil {
				t.Fatal(err)
			}
			store.Close() //nolint:errcheck
			idx.Close()   //nolint:errcheck
			if _, lines := f.search(t, "MAILBOX INBOX SAVEDBEFORE 1d", "mailbox", "uid"); folderUIDs(lines) != "INBOX:1" {
				t.Fatalf("setup: the source does not read as saved long ago: %v", lines)
			}
			if code, lines, raw := f.copyMove(t, "move", map[string]any{"destination": "Trash", "query": "MAILBOX INBOX UID 1"}); code != http.StatusOK || len(lines) != 1 || lines[0].Moved != 1 {
				t.Fatalf("move: %d %s", code, raw)
			}
			for _, tc := range []struct{ q, want string }{
				{"MAILBOX Trash SAVEDBEFORE 1d", ""},
				{"MAILBOX Trash SAVEDSINCE 1d", "Trash:1"},
			} {
				if code, lines := f.search(t, tc.q, "mailbox", "uid"); code != http.StatusOK || folderUIDs(lines) != tc.want {
					t.Errorf("%q: %d %q, want %q", tc.q, code, folderUIDs(lines), tc.want)
				}
			}
		})
	}
}
