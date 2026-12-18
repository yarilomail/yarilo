package welcome

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const welcomeText = "From: Postmaster <postmaster@%d>\nTo: %u\nSubject: Welcome, %n\nDate: Mon, 1 Jan 2001 00:00:00 +0000\nMessage-ID: <fixed@x>\n\nHello %u.\n"

// countingDict counts transactions and fails the writes a test names.
type countingDict struct {
	dict.Dict
	begins atomic.Int64
	// failFrom, above 0, lets failFrom-1 writes through and fails the rest.
	failFrom atomic.Int64
}

func (d *countingDict) Begin(ctx context.Context, set *dict.OpSettings) (dict.Tx, error) {
	n := d.begins.Add(1)
	if d.failFrom.Load() > 0 && n >= d.failFrom.Load() {
		return nil, errors.New("dict down")
	}
	return d.Dict.Begin(ctx, set)
}

type rig struct {
	t     *testing.T
	user  string
	info  *mailbox.UserInfo
	dict  *countingDict
	dir   string
	texts *Texts
	box   mailbox.Box
}

func newRig(t *testing.T, user string) *rig {
	t.Helper()
	md, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	r := &rig{t: t, user: user, dict: &countingDict{Dict: md}, dir: t.TempDir(),
		info: &mailbox.UserInfo{Username: user, Home: t.TempDir(), Driver: "maildir", SessionID: "s"}}
	r.write("default", welcomeText)
	if r.texts, err = New(filepath.Join(r.dir, "%d.eml")); err != nil {
		t.Fatal(err)
	}
	store := maildir.New().OpenUser(r.info)
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	r.box = mailboxbase.Open(store, file.New().OpenUser(r.info))
	return r
}

func (r *rig) write(name, text string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name+".eml"), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) op() *dict.OpSettings { return &dict.OpSettings{Username: r.user, HomeDir: r.info.Home} }

// saver saves into INBOX through mailops, as the backend API does.
func (r *rig) saver(box mailbox.Box) Saver {
	return func(msg []byte) (uint32, error) {
		ops := mailops.New(mailops.Config{Protocol: "test"}, box, r.info)
		saved, err := ops.Save(box, "INBOX", nil, mailops.SaveRequest{Body: bytes.NewReader(msg), Size: int64(len(msg))})
		if err != nil {
			return 0, err
		}
		return saved.Meta.UID, nil
	}
}

func (r *rig) send() (uint32, error) {
	return r.sendWith(r.box, r.saver(r.box))
}

func (r *rig) sendWith(box mailbox.Box, save Saver) (uint32, error) {
	return Send(context.Background(), r.dict, r.op(), r.texts, box, r.user, save)
}

func (r *rig) inbox() []*mailbox.MessageMeta {
	r.t.Helper()
	f, err := r.box.Folder("INBOX", 0)
	if err != nil {
		r.t.Fatal(err)
	}
	msgs, err := r.box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		r.t.Fatal(err)
	}
	return msgs
}

func (r *rig) entry() string {
	r.t.Helper()
	v, found, err := r.dict.Dict.Lookup(context.Background(), r.op(), Entry)
	if err != nil {
		r.t.Fatal(err)
	}
	if !found {
		return ""
	}
	return string(v[0])
}

func (r *rig) body(m *mailbox.MessageMeta) string {
	r.t.Helper()
	rc, err := r.box.OpenMessage("INBOX", m)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rc.Close() //nolint:errcheck
	b, err := io.ReadAll(rc)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// One message, filled for the user, with its own Date and Message-ID, and the
// entry welcomed; a second call is refused and adds nothing.
func TestAUserIsWelcomedOnce(t *testing.T) {
	r := newRig(t, "alice@example.com")
	uid, err := r.send()
	if err != nil || uid != 1 {
		t.Fatalf("send: uid %d, %v", uid, err)
	}
	msgs := r.inbox()
	if len(msgs) != 1 || msgs[0].UID != uid || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("%d messages, entry %q", len(msgs), r.entry())
	}
	b := r.body(msgs[0])
	for _, want := range []string{"To: alice@example.com\r\n", "Subject: Welcome, alice\r\n", "Hello alice@example.com.\r\n",
		"Message-ID: <" + messageID("alice@example.com") + ">\r\n"} {
		if !strings.Contains(b, want) {
			t.Errorf("no %q in\n%s", want, b)
		}
	}
	if strings.Contains(b, "fixed@x") || strings.Contains(b, "2001") {
		t.Errorf("the text's own Date or Message-ID kept:\n%s", b)
	}
	if _, err := r.send(); !errors.Is(err, ErrWelcomed) || len(r.inbox()) != 1 {
		t.Fatalf("second send: %v, %d messages; want ErrWelcomed and still one", err, len(r.inbox()))
	}
}

// failingSaves fails every Save of the box it wraps while on.
type failingSaves struct {
	mailbox.Box
	on *atomic.Bool
}

func (b failingSaves) Save(folder string, rd io.Reader, uid uint32, size int64, flags, kw []string, guid [16]byte) (string, uint32, [16]byte, error) {
	if b.on.Load() {
		return "", 0, guid, errors.New("disk full")
	}
	return b.Box.Save(folder, rd, uid, size, flags, kw, guid)
}

// A save that fails on storage keeps pending: it may have written. The next
// call finds nothing and saves once.
func TestAStorageFailureKeepsPendingAndTheNextCallSavesOnce(t *testing.T) {
	r := newRig(t, "disk@example.com")
	var on atomic.Bool
	on.Store(true)
	box := failingSaves{Box: r.box, on: &on}
	if _, err := r.sendWith(box, r.saver(box)); err == nil || !strings.HasPrefix(r.entry(), "pending ") || len(r.inbox()) != 0 {
		t.Fatalf("failed save: %v, entry %q, %d messages; want an error, pending, none", err, r.entry(), len(r.inbox()))
	}
	on.Store(false)
	if _, err := r.send(); err != nil || len(r.inbox()) != 1 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("next call: %v, %d messages, entry %q", err, len(r.inbox()), r.entry())
	}
}

// A save the quota refused wrote nothing, so pending goes: the entry is as
// before the call.
func TestAQuotaRefusalLeavesNoEntry(t *testing.T) {
	r := newRig(t, "full@example.com")
	refused := &mailops.RefusedError{Reason: mailops.RefusedMailSize, Size: 10, Max: 1}
	_, err := r.sendWith(r.box, func([]byte) (uint32, error) { return 0, refused })
	if !errors.As(err, new(*mailops.RefusedError)) || r.entry() != "" {
		t.Fatalf("refused: %v, entry %q; want the refusal and no entry", err, r.entry())
	}
	if _, err := r.send(); err != nil || len(r.inbox()) != 1 {
		t.Fatalf("with room: %v, %d messages", err, len(r.inbox()))
	}
}

// burnsUID records the save, which gives out the UID, then takes the message
// away and fails: UIDNEXT moved, and no message is there.
type burnsUID struct {
	mailbox.Box
	on *atomic.Bool
}

func (b burnsUID) RecordSaved(f *mailbox.Folder, folder, saved string, m *mailbox.MessageMeta) error {
	if err := b.Box.RecordSaved(f, folder, saved, m); err != nil || !b.on.Load() {
		return err
	}
	if _, _, err := b.Box.ExpungeMarked(f, folder, []*mailbox.MessageMeta{m}); err != nil {
		return err
	}
	return errors.New("record: the write after the UID failed")
}

// A save that fails after INBOX gave out its UID leaves pending: the next call
// searches, finds nothing, and saves.
func TestASaveThatFailedAfterItsUIDIsRetried(t *testing.T) {
	r := newRig(t, "uid@example.com")
	var on atomic.Bool
	on.Store(true)
	box := burnsUID{Box: r.box, on: &on}
	if _, err := r.sendWith(box, r.saver(box)); err == nil || !strings.HasPrefix(r.entry(), "pending ") {
		t.Fatalf("burnt UID: %v, entry %q", err, r.entry())
	}
	on.Store(false)
	uid, err := r.send()
	if err != nil || uid < 2 || len(r.inbox()) != 1 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("next call: uid %d, %v, %d messages, entry %q", uid, err, len(r.inbox()), r.entry())
	}
}

// welcomed not written leaves pending and the message: the next call finds it
// by its Message-ID, answers its UID and saves no second one.
func TestPendingWithTheMessageThereIsFinished(t *testing.T) {
	r := newRig(t, "crash@example.com")
	r.dict.failFrom.Store(2) // pending goes through, welcomed does not
	if _, err := r.send(); err == nil || len(r.inbox()) != 1 || !strings.HasPrefix(r.entry(), "pending ") {
		t.Fatalf("lost welcomed: %v, %d messages, entry %q", err, len(r.inbox()), r.entry())
	}
	r.dict.failFrom.Store(0)
	uid, err := r.send()
	if err != nil || uid != r.inbox()[0].UID || len(r.inbox()) != 1 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("next call: uid %d, %v, %d messages, entry %q", uid, err, len(r.inbox()), r.entry())
	}
}

// pending with the message expunged by the user sends it once more: accepted
// in the plan (docs-internal#474).
func TestPendingWithTheMessageGoneSendsItAgain(t *testing.T) {
	r := newRig(t, "gone@example.com")
	r.dict.failFrom.Store(2)
	_, _ = r.send()
	r.dict.failFrom.Store(0)
	f, err := r.box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.box.ExpungeMarked(f, "INBOX", r.inbox()); err != nil {
		t.Fatal(err)
	}
	uid, err := r.send()
	if err != nil || uid < 2 || len(r.inbox()) != 1 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("after the expunge: uid %d, %v, %d messages, entry %q", uid, err, len(r.inbox()), r.entry())
	}
}

// pending not written: nothing saved, nothing left; the next call does it all.
func TestPendingNotWrittenSavesNothing(t *testing.T) {
	r := newRig(t, "nopending@example.com")
	r.dict.failFrom.Store(1)
	if _, err := r.send(); err == nil || len(r.inbox()) != 0 || r.entry() != "" {
		t.Fatalf("no pending: %v, %d messages, entry %q", err, len(r.inbox()), r.entry())
	}
	r.dict.failFrom.Store(0)
	if _, err := r.send(); err != nil || len(r.inbox()) != 1 {
		t.Fatalf("next call: %v, %d messages", err, len(r.inbox()))
	}
}

// A text that cannot be read or parsed at the call answers an error, and
// nothing is written to the metadata or the INBOX.
func TestATextThatDoesNotParseWritesNothing(t *testing.T) {
	r := newRig(t, "bob@broken.test")
	r.write("broken.test", "no header block here")
	if _, err := r.send(); err == nil || !strings.Contains(err.Error(), "broken.test.eml") {
		t.Fatalf("broken text: %v; want an error naming the file", err)
	}
	if r.dict.begins.Load() != 0 || len(r.inbox()) != 0 {
		t.Fatalf("broken text: %d writes, %d messages; want none", r.dict.begins.Load(), len(r.inbox()))
	}
	if err := os.Remove(filepath.Join(r.dir, "default.eml")); err != nil {
		t.Fatal(err)
	}
	r2 := &rig{t: t, user: "carol@other.test", info: r.info, dict: r.dict, dir: r.dir, texts: r.texts, box: r.box}
	if _, err := r2.send(); err == nil || r.dict.begins.Load() != 0 {
		t.Fatalf("default gone: %v, %d writes; want an error and none", err, r.dict.begins.Load())
	}
}

// failingRenewals fails every renewal once out is set.
type failingRenewals struct {
	locks.Locker
	out atomic.Bool
}

func (f *failingRenewals) Renew(ctx context.Context, id string, ttl time.Duration) error {
	if f.out.Load() {
		return errors.New("locks: service unavailable: down")
	}
	return f.Locker.Renew(ctx, id, ttl)
}

// A call whose lock ran out writes neither the entry nor the message: another
// call may already be in.
func TestALostLockWritesNothing(t *testing.T) {
	r := newRig(t, "lost@example.com")
	l := &failingRenewals{Locker: lockstest.Server(t)()}
	h, err := locks.Take(locks.WithSite(context.Background(), "test-welcome"), l, locks.WelcomeKey(r.user), locks.Owner(r.user, r.info.LockID()), time.Second, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Release() //nolint:errcheck
	l.out.Store(true)
	time.Sleep(1300 * time.Millisecond)
	if _, err := r.send(); err == nil || len(r.inbox()) != 0 || r.entry() != "" {
		t.Fatalf("lost lock: %v, %d messages, entry %q; want an error and nothing", err, len(r.inbox()), r.entry())
	}
}

// The domain's file when it has one, the default for the rest, and a changed
// file from the next call on.
func TestTheDomainFileOrTheDefaultReadAtEachCall(t *testing.T) {
	r := newRig(t, "x@example.com")
	r.write("own.test", "Subject: own\n\nown text\n")
	for domain, want := range map[string]string{"own.test": "own text", "OWN.TEST": "own text", "other.test": "Hello %u."} {
		b, err := r.texts.For(domain)
		if err != nil || !strings.Contains(string(b), want) {
			t.Errorf("For(%q) = %q, %v; want %q", domain, b, err, want)
		}
	}
	r.write("own.test", "Subject: own\n\nchanged text\n")
	if b, _ := r.texts.For("own.test"); !strings.Contains(string(b), "changed text") {
		t.Errorf("a changed file not read: %q", b)
	}
}

// New is off with no path and refuses a default it cannot use.
func TestNewRefusesWhatItCannotUse(t *testing.T) {
	if w, err := New(""); w != nil || err != nil {
		t.Fatalf("empty path: %v, %v", w, err)
	}
	dir := t.TempDir()
	if _, err := New(filepath.Join(dir, "%d.eml")); err == nil {
		t.Error("no default: started")
	}
	if err := os.WriteFile(filepath.Join(dir, "default.eml"), []byte("no header block"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(filepath.Join(dir, "%d.eml")); err == nil || !strings.Contains(err.Error(), "default.eml") {
		t.Errorf("a default that does not parse: %v", err)
	}
}

// List names default and each domain with a file, sorted, and passes over
// what a mounted ConfigMap keeps beside them; Get answers a name's text as
// stored and refuses a name no file can have.
func TestListAndGet(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{"default": welcomeText, "b.test": "Subject: b\n\nb\n", "a.test": "Subject: a\n\na\n"} {
		if err := os.WriteFile(filepath.Join(dir, name+".eml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "..2026_12_18_01_00_00.1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "..data.eml"), []byte(welcomeText), 0o600); err != nil {
		t.Fatal(err)
	}
	tx, err := New(filepath.Join(dir, "%d.eml"))
	if err != nil {
		t.Fatal(err)
	}
	names, err := tx.List()
	if err != nil || !slices.Equal(names, []string{"a.test", "b.test", "default"}) {
		t.Errorf("List = %v, %v", names, err)
	}
	if b, err := tx.Get("default"); err != nil || string(b) != welcomeText {
		t.Errorf("Get(default) = %q, %v; want the text unfilled", b, err)
	}
	if _, err := tx.Get("none.test"); !errors.Is(err, ErrNoText) {
		t.Errorf("Get(none.test) = %v, want ErrNoText", err)
	}
	for _, bad := range []string{"../default", "a/b", ".hidden", "-a.test", "a..b", "..data"} {
		if _, err := tx.Get(bad); !errors.Is(err, ErrBadName) {
			t.Errorf("Get(%q) = %v, want ErrBadName", bad, err)
		}
	}
	one := filepath.Join(dir, "default.eml")
	tx1, err := New(one)
	if err != nil {
		t.Fatal(err)
	}
	if names, err := tx1.List(); err != nil || !slices.Equal(names, []string{"default"}) {
		t.Errorf("a path without %%d: List = %v, %v", names, err)
	}
	if _, err := tx1.Get("a.test"); !errors.Is(err, ErrNoText) {
		t.Errorf("a path without %%d: Get(a.test) = %v, want ErrNoText", err)
	}
}

// The Message-ID comes from the user: the same for one user every time, and
// another for another user; the search reads it from the header alone.
func TestTheMessageIDComesFromTheUser(t *testing.T) {
	a, b := messageID("a@example.com"), messageID("b@example.com")
	if a != messageID("a@example.com") || a == b || !strings.HasPrefix(a, "welcome.") || !strings.HasSuffix(a, "@example.com") {
		t.Errorf("ids %q %q", a, b)
	}
	if id := messageID("bare"); !strings.HasSuffix(id, "@localhost") {
		t.Errorf("a user without a domain: %q", id)
	}
	id, err := headerMessageID(strings.NewReader("Subject: x\r\nmessage-id:  <Welcome.ABC@x>\r\n\r\nMessage-ID: <body@x>\r\n"))
	if err != nil || id != "<welcome.abc@x>" {
		t.Errorf("header id %q %v", id, err)
	}
	if id, _ := headerMessageID(strings.NewReader("Subject: x\r\n\r\nMessage-ID: <body@x>\r\n")); id != "" {
		t.Errorf("an id from the body: %q", id)
	}
	if id, _ := headerMessageID(strings.NewReader("Subject: x")); id != "" {
		t.Errorf("a header with no end: %q", id)
	}
}

// A text knows only the user: %u, %n, %d and %% are filled, any other %
// stays as written, and a link escaped as %%d0%bf keeps its bytes.
func TestOnlyTheUserIsFilledIn(t *testing.T) {
	text := "Subject: Hi %n\n Folded %d\nDate: old\n continued\n\n%u at %d, host %h, id %i, 100%% done,\n" +
		"https://own.test/%%d0%bf and raw %d0, end %"
	got := string(build(fill([]byte(text), "ivan@own.test"), "id@x", time.Now()))
	for _, want := range []string{
		"Subject: Hi ivan\r\n Folded own.test\r\n",
		"ivan@own.test at own.test, host %h, id %i, 100% done,\r\n",
		"https://own.test/%d0%bf and raw own.test0, end %",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "Date: old") || strings.Contains(got, "continued") {
		t.Errorf("the text's Date and its continuation kept:\n%s", got)
	}
	if got := string(fill([]byte("%u|%n|%d"), "bare")); got != "bare|bare|" {
		t.Errorf("a user without a domain: %q, want bare|bare|", got)
	}
}
