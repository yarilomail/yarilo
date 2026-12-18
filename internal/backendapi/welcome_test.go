package backendapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

const welcomeDefault = "From: Postmaster <postmaster@%d>\nSubject: Welcome, %n\n\nHello %u.\n"

// lookupCounter counts the metadata reads.
type lookupCounter struct {
	dict.Dict
	lookups atomic.Int64
}

func (d *lookupCounter) Lookup(ctx context.Context, set *dict.OpSettings, key string) ([][]byte, bool, error) {
	d.lookups.Add(1)
	return d.Dict.Lookup(ctx, set, key)
}

type welcomeFixture struct {
	*createFixture
	dir  string
	meta *lookupCounter
}

// newWelcomeFixture serves user/create and the welcome on driver, with the
// texts in a directory of their own; off when on is false. rules turn the
// quota on.
func newWelcomeFixture(t *testing.T, driver string, on bool, rules ...string) *welcomeFixture {
	t.Helper()
	f := newCreateFixture(t, driver, lockstest.Server(t)())
	f.ts.Close()
	md, err := dict.Open(dict.Config{Driver: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	w := &welcomeFixture{createFixture: f, dir: t.TempDir(), meta: &lookupCounter{Dict: md}}
	w.write("default", welcomeDefault)
	var texts *welcome.Texts
	if on {
		if texts, err = welcome.New(filepath.Join(w.dir, "%d.eml")); err != nil {
			t.Fatal(err)
		}
	}
	resolver := &mailbox.Resolver{Root: strings.TrimSuffix(f.info.Home, "/example.com/new"), HomeTemplate: "%d/%n", DefaultQuotaRules: rules}
	s := New(Options{
		Mailbox: mailbox.Validating(f.mb, mailbox.DefaultNameRules()), Index: file.New(), Resolver: resolver,
		AuthClient: spawnAuthMaster(t, f.udb), Locker: lockstest.Server(t)(), MetadataDict: w.meta, Welcome: texts,
		Namespaces: []config.NamespaceConfig{{Type: "personal", Prefix: "", Separator: "/", List: "yes", Inbox: true}},
		Save: mailops.Config{
			Quota: mailops.QuotaConfig{Engine: len(rules) > 0, Policy: quota.Policy{StoragePercentage: 100, MessagePercentage: 100}},
		},
	})
	f.ts = httptest.NewServer(s.Handler())
	t.Cleanup(f.ts.Close)
	return w
}

func (w *welcomeFixture) write(name, text string) {
	if err := os.WriteFile(filepath.Join(w.dir, name+".eml"), []byte(text), 0o600); err != nil {
		panic(err)
	}
}

type welcomeAnswer struct {
	Status string `json:"status"`
	UID    uint32 `json:"uid"`
	Error  string `json:"error"`
}

func (w *welcomeFixture) welcome(t *testing.T) (int, welcomeAnswer) {
	t.Helper()
	code, body := doJSON(t, w.ts, http.MethodPost, "/api/backend/user/welcome", "", map[string]any{"user": newUser})
	var a welcomeAnswer
	_ = json.Unmarshal(body, &a)
	if a.Error == "" && code != http.StatusOK {
		a.Error = string(body)
	}
	return code, a
}

// inbox is the INBOX's messages and the text of each.
func (w *welcomeFixture) inbox(t *testing.T) []string {
	t.Helper()
	store := w.mb.OpenUser(w.info)
	defer store.Close() //nolint:errcheck
	box := mailboxbase.Open(store, file.New().OpenUser(w.info))
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		rc, err := box.OpenMessage("INBOX", m)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		out = append(out, string(b))
	}
	return out
}

func (w *welcomeFixture) entry(t *testing.T) string {
	t.Helper()
	v, found, err := w.meta.Dict.Lookup(context.Background(), &dict.OpSettings{Username: newUser, HomeDir: w.info.Home}, welcome.Entry)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return ""
	}
	return string(v[0])
}

// On each driver a created user gets the message once, filled for it, at the
// UID the call answers; a second call answers 409 and adds nothing.
func TestUserWelcomeOnEachDriver(t *testing.T) {
	for driver := range createDrivers {
		t.Run(driver, func(t *testing.T) {
			w := newWelcomeFixture(t, driver, true)
			if code, body := w.create(t, newUser); code != http.StatusOK {
				t.Fatalf("create: %d %s", code, body)
			}
			code, a := w.welcome(t)
			if code != http.StatusOK || a.Status != "welcomed" || a.UID != 1 {
				t.Fatalf("welcome: %d %+v", code, a)
			}
			msgs := w.inbox(t)
			if len(msgs) != 1 || !strings.Contains(msgs[0], "Hello new@example.com.\r\n") || !strings.Contains(msgs[0], "Subject: Welcome, new\r\n") ||
				!strings.HasPrefix(w.entry(t), "welcomed ") {
				t.Fatalf("%d messages, entry %q:\n%v", len(msgs), w.entry(t), msgs)
			}
			if code, a := w.welcome(t); code != http.StatusConflict || !strings.Contains(a.Error, "already welcomed") || len(w.inbox(t)) != 1 {
				t.Fatalf("second welcome: %d %+v, %d messages", code, a, len(w.inbox(t)))
			}
		})
	}
}

// No structure answers 409 and makes none; an unknown user answers 404.
func TestUserWelcomeRefusals(t *testing.T) {
	w := newWelcomeFixture(t, "maildir", true)
	if code, a := w.welcome(t); code != http.StatusConflict || !strings.Contains(a.Error, "user/create") {
		t.Fatalf("no structure: %d %+v", code, a)
	}
	if inbox, _ := w.structure(t); inbox || w.entry(t) != "" {
		t.Fatalf("no structure: INBOX made %v, entry %q", inbox, w.entry(t))
	}
	code, _ := doJSON(t, w.ts, http.MethodPost, "/api/backend/user/welcome", "", map[string]any{"user": "nobody@example.com"})
	if code != http.StatusNotFound {
		t.Fatalf("unknown user: %d", code)
	}
	if code, _ := doJSON(t, w.ts, http.MethodPost, "/api/backend/user/welcome", "", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("no user: %d", code)
	}
}

// Off, the three routes answer 412 and no metadata is read.
func TestWelcomeOffAnswers412AndReadsNothing(t *testing.T) {
	w := newWelcomeFixture(t, "maildir", false)
	if code, body := w.create(t, newUser); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	for path, body := range map[string]any{
		"/api/backend/user/welcome":          map[string]any{"user": newUser},
		"/api/backend/welcome/template/list": map[string]any{},
		"/api/backend/welcome/template/get":  map[string]any{"name": "default"},
	} {
		if code, b := doJSON(t, w.ts, http.MethodPost, path, "", body); code != http.StatusPreconditionFailed || !strings.Contains(string(b), "not configured") {
			t.Errorf("%s: %d %s", path, code, b)
		}
	}
	if n := w.meta.lookups.Load(); n != 0 || len(w.inbox(t)) != 0 {
		t.Fatalf("off: %d metadata reads, %d messages; want none", n, len(w.inbox(t)))
	}
}

// Two calls at once give one message: the second waits for the lock and finds
// the user welcomed.
func TestTwoWelcomesAtOnceGiveOneMessage(t *testing.T) {
	w := newWelcomeFixture(t, "sdbox", true)
	if code, body := w.create(t, newUser); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	release := make(chan struct{})
	var first atomic.Bool
	welcomeHeld = func() {
		if first.CompareAndSwap(false, true) {
			<-release
		}
	}
	t.Cleanup(func() { welcomeHeld = func() {} })
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			code, _ := w.welcome(t)
			codes <- code
		})
	}
	for !first.Load() {
		runtime.Gosched()
	}
	close(release)
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for c := range codes {
		got[c]++
	}
	if got[http.StatusOK] != 1 || got[http.StatusConflict] != 1 || len(w.inbox(t)) != 1 {
		t.Fatalf("answers %v, %d messages; want one 200, one 409, one message", got, len(w.inbox(t)))
	}
}

// A message the quota refuses answers 507 and leaves no entry, so a later call
// with room sends it.
func TestWelcomeOverQuotaLeavesNoEntry(t *testing.T) {
	w := newWelcomeFixture(t, "maildir", true, "*:bytes=10")
	if code, body := w.create(t, newUser); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if code, a := w.welcome(t); code != http.StatusInsufficientStorage || w.entry(t) != "" || len(w.inbox(t)) != 0 {
		t.Fatalf("over quota: %d %+v, entry %q, %d messages", code, a, w.entry(t), len(w.inbox(t)))
	}
}

// A domain's text that does not parse at the call answers 500 naming the
// file, and nothing is written.
func TestWelcomeWithABrokenTextWritesNothing(t *testing.T) {
	w := newWelcomeFixture(t, "maildir", true)
	if code, body := w.create(t, newUser); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	w.write("example.com", "no header block")
	if code, a := w.welcome(t); code != http.StatusInternalServerError || !strings.Contains(a.Error, "example.com.eml") ||
		w.entry(t) != "" || len(w.inbox(t)) != 0 {
		t.Fatalf("broken text: %d %+v, entry %q, %d messages", code, a, w.entry(t), len(w.inbox(t)))
	}
	w.write("example.com", "Subject: own\n\nown text\n")
	if code, _ := w.welcome(t); code != http.StatusOK || !strings.Contains(w.inbox(t)[0], "own text") {
		t.Fatalf("fixed text, no restart: %d, %v", code, w.inbox(t))
	}
}

// list names the texts; get answers one as stored, 404 for a name without
// one and 400 for a name no text can have.
func TestWelcomeTemplateListAndGet(t *testing.T) {
	w := newWelcomeFixture(t, "maildir", true)
	w.write("example.org", "Subject: org\n\norg\n")
	code, body := doJSON(t, w.ts, http.MethodPost, "/api/backend/welcome/template/list", "", map[string]any{})
	if code != http.StatusOK || strings.TrimSpace(string(body)) != `{"templates":["default","example.org"]}` {
		t.Fatalf("list: %d %s", code, body)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.ts.URL+"/api/backend/welcome/template/get", strings.NewReader(`{"name":"default"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK || string(b) != welcomeDefault || resp.Header.Get("Content-Type") != "message/rfc822" {
		t.Fatalf("get default: %d %q %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
	for name, want := range map[string]int{"none.test": http.StatusNotFound, "../etc": http.StatusBadRequest, "": http.StatusBadRequest} {
		if code, b := doJSON(t, w.ts, http.MethodPost, "/api/backend/welcome/template/get", "", map[string]any{"name": name}); code != want {
			t.Errorf("get %q: %d %s, want %d", name, code, b, want)
		}
	}
}
