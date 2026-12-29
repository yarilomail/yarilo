package backendapi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/agestream"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

const saveBody = "From: a@example.com\r\nTo: new@example.com\r\nSubject: imported\r\nMessage-ID: <imp@x>\r\n\r\nbody\r\n"

// indexedFTS records the index requests a save makes.
type indexedFTS struct {
	fakeFTS
	// toldMu is its own name: fakeFTS.mu guards what the embedded calls record.
	toldMu sync.Mutex
	told   []string
}

func (f *indexedFTS) Index(_ string, m fts.MailboxRef, uid uint32, _ int) error {
	f.toldMu.Lock()
	defer f.toldMu.Unlock()
	f.told = append(f.told, fmt.Sprintf("%s %d", m.Name, uid))
	return nil
}

func (f *indexedFTS) indexed() []string {
	f.toldMu.Lock()
	defer f.toldMu.Unlock()
	return append([]string(nil), f.told...)
}

type saveFixture struct {
	*createFixture
	fts *indexedFTS
	// locker is the backend API's lock service, for a test that listens.
	locker locks.Locker
}

// newSaveFixture is a backend API with the save wired as a delivery has it,
// on one driver, for newUser; rules are the user's quota rules.
func newSaveFixture(t *testing.T, driver string, rules ...string) *saveFixture {
	t.Helper()
	return newSaveFixtureOn(t, newCreateFixture(t, driver, lockstest.Server(t)()), nil, rules...)
}

// newSaveFixtureOn serves f's store, under crypt when it is set.
func newSaveFixtureOn(t *testing.T, f *createFixture, crypt *mailcrypt.Layer, rules ...string) *saveFixture {
	t.Helper()
	return newSaveFixtureNS(t, f, crypt, config.NamespaceConfig{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}, rules...)
}

// newSaveFixtureNS is newSaveFixtureOn with ns as the personal namespace.
func newSaveFixtureNS(t *testing.T, f *createFixture, crypt *mailcrypt.Layer, ns config.NamespaceConfig, rules ...string) *saveFixture {
	t.Helper()
	f.ts.Close()
	ftsc := &indexedFTS{}
	locker := lockstest.Server(t)()
	resolver := &mailbox.Resolver{Root: strings.TrimSuffix(f.info.Home, "/example.com/new"), HomeTemplate: "%d/%n", DefaultQuotaRules: rules}
	// The namespace's special uses, folded as the config loader folds them.
	specialUse := map[string]string{}
	for name, mb := range ns.Mailboxes {
		if mb.SpecialUse != "" {
			specialUse[name] = mb.SpecialUse
		}
	}
	s := New(Options{
		SpecialUseDefaults: specialUse,
		Mailbox:            mailbox.Validating(f.mb, mailbox.DefaultNameRules()), Index: file.New(), Resolver: resolver,
		AuthClient: spawnAuthMaster(t, f.udb), Locker: locker, Crypt: crypt,
		Namespaces: []config.NamespaceConfig{ns},
		Save: mailops.Config{
			FTS: ftsc, FTSAutoindex: true,
			Quota: mailops.QuotaConfig{Engine: len(rules) > 0, Policy: quota.Policy{StoragePercentage: 100, MessagePercentage: 100}, MailSize: 4096},
		},
	})
	f.ts = httptest.NewServer(s.Handler())
	t.Cleanup(f.ts.Close)
	return &saveFixture{createFixture: f, fts: ftsc, locker: locker}
}

type saveAnswer struct {
	UID   uint32 `json:"uid"`
	GUID  string `json:"guid"`
	Error string `json:"error"`
}

func (f *saveFixture) save(t *testing.T, q url.Values, body string) (int, saveAnswer) {
	t.Helper()
	if q.Get("user") == "" {
		q.Set("user", newUser)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.ts.URL+"/api/backend/message/save?"+q.Encode(), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "message/rfc822")
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var a saveAnswer
	_ = json.NewDecoder(resp.Body).Decode(&a)
	return resp.StatusCode, a
}

// messages is what the folder's index holds, and the body of each.
func (f *saveFixture) messages(t *testing.T, folder string) ([]*mailbox.MessageMeta, []string) {
	t.Helper()
	store := f.mb.OpenUser(f.info)
	defer store.Close() //nolint:errcheck
	idx := file.New().OpenUser(f.info)
	defer idx.Close() //nolint:errcheck
	box := mailboxbase.Open(store, idx)
	fo, err := idx.OpenFolder(folder, 0)
	if err != nil {
		t.Fatal(err)
	}
	metas, err := idx.GetMessages(fo.ID, mailbox.SeqSet{{From: 1, To: mailbox.MaxUID}})
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, m := range metas {
		rc, err := box.OpenMessage(folder, m)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		bodies = append(bodies, string(b))
	}
	return metas, bodies
}

// A save into an INBOX not made yet makes the structure and keeps the message
// with the INTERNALDATE, the GUID and the uid asked for; a uid below the next
// one is given the next one. FTS is told.
func TestMessageSaveKeepsWhatItWasGiven(t *testing.T) {
	for driver := range createDrivers {
		t.Run(driver, func(t *testing.T) {
			f := newSaveFixture(t, driver)
			received := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
			const guid = "0123456789abcdef0123456789abcdef"
			code, a := f.save(t, url.Values{"received": {received.Format(time.RFC3339)}, "guid": {guid}, "uid": {"10"}}, saveBody)
			if code != http.StatusOK || a.UID != 10 || a.GUID != guid {
				t.Fatalf("first save: %d %+v, want uid 10 and the guid asked for", code, a)
			}
			if code, a := f.save(t, url.Values{}, saveBody); code != http.StatusOK || a.UID != 11 {
				t.Fatalf("a save asking nothing: %d %+v, want uid 11", code, a)
			}
			if code, a := f.save(t, url.Values{"uid": {"5"}}, saveBody); code != http.StatusOK || a.UID != 12 {
				t.Fatalf("a uid below the next one: %d %+v, want the next one, 12", code, a)
			}
			metas, bodies := f.messages(t, "INBOX")
			if len(metas) != 3 || metas[0].UID != 10 || !metas[0].InternalDate.Equal(received) ||
				mailbox.FormatObjectID(metas[0].GUID) != guid {
				t.Fatalf("INBOX holds %d, first %+v", len(metas), metas[0])
			}
			for i, b := range bodies {
				if b != saveBody {
					t.Errorf("message %d reads %q, want the bytes sent", metas[i].UID, b)
				}
			}
			deadline := time.Now().Add(3 * time.Second)
			for len(f.fts.indexed()) < 3 && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if got := f.fts.indexed(); len(got) != 3 {
				t.Errorf("FTS was told %v, want the three saves", got)
			}
		})
	}
}

// A missing folder other than INBOX, an unknown user and bad arguments are
// refused, and nothing is written.
func TestMessageSaveRefusals(t *testing.T) {
	f := newSaveFixture(t, "sdbox")
	for _, tc := range []struct {
		name string
		q    url.Values
		want int
	}{
		{"missing folder", url.Values{"folder": {"Archive"}}, http.StatusNotFound},
		{"unknown user", url.Values{"user": {"nobody@example.com"}}, http.StatusNotFound},
		{"bad received", url.Values{"received": {"yesterday"}}, http.StatusBadRequest},
		{"bad guid", url.Values{"guid": {"xyz"}}, http.StatusBadRequest},
		{"bad uid", url.Values{"uid": {"0"}}, http.StatusBadRequest},
	} {
		if code, a := f.save(t, tc.q, saveBody); code != tc.want {
			t.Errorf("%s: %d %q, want %d", tc.name, code, a.Error, tc.want)
		}
	}
	if _, err := os.Stat(f.info.Home); err == nil {
		t.Error("a refused save made the user's home")
	}
}

// Over the quota the save is 507; over the size bound 413 before the body is
// read. Nothing is kept either way.
func TestMessageSaveQuota(t *testing.T) {
	f := newSaveFixture(t, "maildir", "*:bytes=200")
	if code, a := f.save(t, url.Values{}, saveBody); code != http.StatusOK {
		t.Fatalf("first save under the quota: %d %q", code, a.Error)
	}
	if code, a := f.save(t, url.Values{}, saveBody+strings.Repeat("x", 150)); code != http.StatusInsufficientStorage {
		t.Errorf("over the quota: %d %q, want 507", code, a.Error)
	}
	if code, a := f.save(t, url.Values{}, strings.Repeat("y", 5000)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("over quota_mail_size: %d %q, want 413", code, a.Error)
	}
	if metas, _ := f.messages(t, "INBOX"); len(metas) != 1 {
		t.Errorf("INBOX holds %d after the refusals, want the first save only", len(metas))
	}
}

// A body shorter than its Content-Length keeps nothing.
func TestMessageSaveShortBody(t *testing.T) {
	f := newSaveFixture(t, "mdbox")
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", strings.TrimPrefix(f.ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck
	fmt.Fprintf(conn, "POST /api/backend/message/save?user=%s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s",
		url.QueryEscape(newUser), len(saveBody)+100, saveBody)
	conn.(*net.TCPConn).CloseWrite() //nolint:errcheck
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("short body: %d, want 400", resp.StatusCode)
	}
	if metas, _ := f.messages(t, "INBOX"); len(metas) != 0 {
		t.Errorf("a short body left %d messages", len(metas))
	}
}

// Under the server's key a saved message is sealed on disk and reads back in
// clear through the store.
func TestMessageSaveIsSealedUnderCrypt(t *testing.T) {
	server, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	l := mailcrypt.New(mailcrypt.Options{Ring: mailcrypt.NewRing(mailcrypt.RingOptions{KeyType: keyfile.X25519, UserKey: "server",
		PasswordDerivations: 1, ServerRecipient: server.Recipient(), ServerIdentities: []age.Identity{server}})})
	cf := newCreateFixture(t, "maildir", nil)
	cf.mb = maildir.New(maildir.WithCrypt(l))
	f := newSaveFixtureOn(t, cf, l)
	if code, a := f.save(t, url.Values{}, saveBody); code != http.StatusOK {
		t.Fatalf("save under crypt: %d %q", code, a.Error)
	}
	var files []string
	_ = filepath.WalkDir(f.info.Home, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.Contains(p, "/Maildir/cur/") || strings.Contains(p, "/Maildir/new/")) {
			files = append(files, p)
		}
		return nil
	})
	if len(files) != 1 {
		t.Fatalf("message files %v, want one", files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, agestream.Magic) || bytes.Contains(raw, []byte("Subject: imported")) {
		t.Errorf("the file on disk is not sealed: %.60q", raw)
	}
	if _, bodies := f.messages(t, "INBOX"); len(bodies) != 1 || bodies[0] != saveBody {
		t.Errorf("the store reads %q, want the bytes sent", bodies)
	}
}

var _ protocol.Userdb = (*stubIteratorUserdb)(nil)
