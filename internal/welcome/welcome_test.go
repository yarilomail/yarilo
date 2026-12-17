package welcome

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const welcomeText = "From: Postmaster <postmaster@%d>\nTo: %u\nSubject: Welcome, %n\nDate: Mon, 1 Jan 2001 00:00:00 +0000\nMessage-ID: <fixed@x>\n\nHello %u.\n"

// countingDict counts lookups and fails the steps a test names.
type countingDict struct {
	dict.Dict
	lookups    atomic.Int64
	failLookup atomic.Bool
	failCommit atomic.Bool
	// failFrom, above 0, lets failFrom-1 writes through and fails the rest.
	failFrom atomic.Int64
	begins   atomic.Int64
}

func (d *countingDict) Lookup(ctx context.Context, set *dict.OpSettings, key string) ([][]byte, bool, error) {
	d.lookups.Add(1)
	if d.failLookup.Load() {
		return nil, false, errors.New("dict down")
	}
	return d.Dict.Lookup(ctx, set, key)
}

func (d *countingDict) Begin(ctx context.Context, set *dict.OpSettings) (dict.Tx, error) {
	n := d.begins.Add(1)
	if d.failCommit.Load() || d.failFrom.Load() > 0 && n >= d.failFrom.Load() {
		return nil, errors.New("dict down")
	}
	return d.Dict.Begin(ctx, set)
}

// failingSaves fails every Save of the box it wraps while on.
type failingSaves struct {
	mailbox.Box
	on *atomic.Bool
}

func (b failingSaves) Save(folder string, r io.Reader, uid uint32, size int64, flags, kw []string, guid [16]byte) (string, uint32, [16]byte, error) {
	if b.on.Load() {
		return "", 0, guid, errors.New("disk full")
	}
	return b.Box.Save(folder, r, uid, size, flags, kw, guid)
}

type rig struct {
	t      *testing.T
	info   *mailbox.UserInfo
	dict   *countingDict
	locker func() locks.Locker
	dir    string
}

func newRig(t *testing.T, user string) *rig {
	t.Helper()
	md, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	r := &rig{t: t, dict: &countingDict{Dict: md}, locker: lockstest.Server(t), dir: t.TempDir(),
		info: &mailbox.UserInfo{Username: user, Home: t.TempDir(), Driver: "maildir", SessionID: "s"}}
	r.write("default.eml", welcomeText)
	return r
}

func (r *rig) write(name, text string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) welcome() *Welcome {
	r.t.Helper()
	w, err := New(config.WelcomeConfig{MessageFile: filepath.Join(r.dir, "%d.eml"), LockTTL: 30, LockWait: 35}, r.dict, r.locker())
	if err != nil {
		r.t.Fatal(err)
	}
	return w
}

// open opens the user's store as a session does: Init, then the box.
func (r *rig) open() (mailbox.Box, mailops.Config) {
	r.t.Helper()
	store := maildir.New().OpenUser(r.info)
	if err := store.Init(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = store.Close() })
	return mailboxbase.Open(store, file.New().OpenUser(r.info)), mailops.Config{Protocol: "test", Locker: r.locker()}
}

func (r *rig) inbox(box mailbox.Box) []*mailbox.MessageMeta {
	r.t.Helper()
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		r.t.Fatal(err)
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		r.t.Fatal(err)
	}
	return msgs
}

func (r *rig) entry() string {
	r.t.Helper()
	v, found, err := r.dict.Dict.Lookup(context.Background(), &dict.OpSettings{Username: r.info.Username, HomeDir: r.info.Home}, Entry)
	if err != nil {
		r.t.Fatal(err)
	}
	if !found {
		return ""
	}
	return string(v[0])
}

func body(t *testing.T, box mailbox.Box, m *mailbox.MessageMeta) string {
	t.Helper()
	rc, err := box.OpenMessage("INBOX", m)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close() //nolint:errcheck
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A new mailbox gets one message, filled for the user, with its own Date and
// Message-ID; a second open sends none.
func TestANewMailboxIsWelcomedOnce(t *testing.T) {
	r := newRig(t, "alice@example.com")
	w := r.welcome()
	box, cfg := r.open()
	w.Ensure(context.Background(), cfg, box, r.info)
	w.Ensure(context.Background(), cfg, box, r.info)
	msgs := r.inbox(box)
	if len(msgs) != 1 {
		t.Fatalf("%d messages, want 1", len(msgs))
	}
	got := body(t, box, msgs[0])
	for _, want := range []string{"To: alice@example.com\r\n", "Subject: Welcome, alice\r\n", "From: Postmaster <postmaster@example.com>\r\n", "Hello alice@example.com.\r\n", "Message-ID: <welcome."} {
		if !strings.Contains(got, want) {
			t.Errorf("message lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "fixed@x") || strings.Contains(got, "2001") {
		t.Errorf("the file's own Date or Message-ID was kept:\n%s", got)
	}
	if e := r.entry(); !strings.HasPrefix(e, "welcomed ") {
		t.Errorf("entry %q, want welcomed", e)
	}
}

// Two processes opening one new user at once send one message.
func TestTwoProcessesWelcomeOnce(t *testing.T) {
	r := newRig(t, "bob@example.com")
	var wg sync.WaitGroup
	for range 2 {
		w := r.welcome()
		box, cfg := r.open()
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Ensure(context.Background(), cfg, box, r.info)
		}()
	}
	wg.Wait()
	box, _ := r.open()
	if n := len(r.inbox(box)); n != 1 {
		t.Fatalf("%d messages, want 1", n)
	}
	// The entry is written once: the second process finds it under the lock
	// and does not turn "welcomed" into "skipped".
	if e := r.entry(); !strings.HasPrefix(e, "welcomed ") {
		t.Errorf("entry %q, want the first process's welcomed", e)
	}
}

// A mailbox that already holds mail gets no message, only the entry.
func TestAMailboxWithMailIsSkipped(t *testing.T) {
	r := newRig(t, "carol@example.com")
	box, cfg := r.open()
	msg := "Subject: old\r\n\r\nx\r\n"
	if _, err := mailops.New(cfg, box, r.info).Save(box, "INBOX", nil, mailops.SaveRequest{Body: strings.NewReader(msg), Size: int64(len(msg))}); err != nil {
		t.Fatal(err)
	}
	r.welcome().Ensure(context.Background(), cfg, box, r.info)
	if n := len(r.inbox(box)); n != 1 {
		t.Errorf("%d messages, want the one it had", n)
	}
	if e := r.entry(); !strings.HasPrefix(e, "skipped ") {
		t.Errorf("entry %q, want skipped", e)
	}
}

// A migrated user is marked skipped and gets no message.
func TestAMarkedUserGetsNoMessage(t *testing.T) {
	r := newRig(t, "dave@example.com")
	if err := MarkSkipped(context.Background(), r.dict, r.info.Username, r.info.Home); err != nil {
		t.Fatal(err)
	}
	box, cfg := r.open()
	r.welcome().Ensure(context.Background(), cfg, box, r.info)
	if n := len(r.inbox(box)); n != 0 {
		t.Errorf("%d messages, want none", n)
	}
}

// A failure at each step leaves the user to the next open, which sends the
// message once.
func TestAFailedStepIsRetriedAndNeverSentTwice(t *testing.T) {
	for _, c := range []struct {
		step  string
		fail  func(r *rig, saves *atomic.Bool, held func())
		heal  func(r *rig, saves *atomic.Bool)
		after int    // messages after the failed open
		entry string // the entry's state after it
	}{
		{"read", func(r *rig, _ *atomic.Bool, _ func()) { r.dict.failLookup.Store(true) },
			func(r *rig, _ *atomic.Bool) { r.dict.failLookup.Store(false) }, 0, ""},
		{"lock", func(_ *rig, _ *atomic.Bool, held func()) { held() }, func(*rig, *atomic.Bool) {}, 0, ""},
		{"append", func(_ *rig, s *atomic.Bool, _ func()) { s.Store(true) },
			func(_ *rig, s *atomic.Bool) { s.Store(false) }, 0, "pending"},
		// The pending write fails: nothing is added.
		{"entry", func(r *rig, _ *atomic.Bool, _ func()) { r.dict.failCommit.Store(true) },
			func(r *rig, _ *atomic.Bool) { r.dict.failCommit.Store(false) }, 0, ""},
	} {
		t.Run(c.step, func(t *testing.T) {
			r := newRig(t, "erin@example.com")
			w := r.welcome()
			w.wait = 100 * time.Millisecond
			inner, cfg := r.open()
			var saves atomic.Bool
			box := failingSaves{Box: inner, on: &saves}
			var release func()
			held := func() {
				h, err := locks.Take(locks.WithSite(context.Background(), "test"), r.locker(), locks.WelcomeKey(r.info.Username), locks.Owner(r.info.Username, "other"), time.Minute, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				release = func() { _ = h.Release() }
			}
			before := testutil.ToFloat64(failures.WithLabelValues(c.step))
			c.fail(r, &saves, held)
			w.Ensure(context.Background(), cfg, box, r.info)
			if got := testutil.ToFloat64(failures.WithLabelValues(c.step)) - before; got != 1 {
				t.Errorf("failures{step=%s} grew by %v, want 1", c.step, got)
			}
			if n := len(r.inbox(inner)); n != c.after {
				t.Fatalf("after the failed open: %d messages, want %d", n, c.after)
			}
			if got, _, _ := strings.Cut(r.entry(), " "); got != c.entry {
				t.Fatalf("entry after the failed open %q, want state %q", r.entry(), c.entry)
			}
			c.heal(r, &saves)
			if release != nil {
				release()
			}
			w.Ensure(context.Background(), cfg, box, r.info)
			w.Ensure(context.Background(), cfg, box, r.info)
			if n := len(r.inbox(inner)); n != 1 {
				t.Errorf("after the next opens: %d messages, want 1", n)
			}
			if !strings.HasPrefix(r.entry(), "welcomed ") {
				t.Errorf("entry after the next opens %q, want welcomed", r.entry())
			}
		})
	}
}

// With the key empty there is no Welcome, and an open reads nothing.
func TestOffReadsNothing(t *testing.T) {
	r := newRig(t, "frank@example.com")
	w, err := New(config.WelcomeConfig{LockTTL: 30, LockWait: 35}, r.dict, r.locker())
	if err != nil || w != nil {
		t.Fatalf("New with no file: %v, %v; want nil, nil", w, err)
	}
	box, cfg := r.open()
	w.Ensure(context.Background(), cfg, box, r.info)
	if n := r.dict.lookups.Load(); n != 0 {
		t.Errorf("%d dict reads, want none", n)
	}
	if n := len(r.inbox(box)); n != 0 {
		t.Errorf("%d messages, want none", n)
	}
}

// A domain's own file is used; a domain without one gets the default; a
// domain file that does not parse gets the default, a Warn and the counter.
func TestTheDomainFileOrTheDefault(t *testing.T) {
	r := newRig(t, "x@own.test")
	r.write("own.test.eml", "Subject: own %d\n\nown\n")
	r.write("broken.test.eml", "no header block at all")
	w := r.welcome()
	before := testutil.ToFloat64(failures.WithLabelValues("domain_file"))
	for _, c := range []struct{ user, want string }{
		{"x@own.test", "Subject: own own.test"},
		{"x@other.test", "Subject: Welcome, x"},
		{"x@broken.test", "Subject: Welcome, x"},
	} {
		if got := string(w.message(c.user, time.Now())); !strings.Contains(got, c.want) {
			t.Errorf("%s: no %q in\n%s", c.user, c.want, got)
		}
	}
	if got := testutil.ToFloat64(failures.WithLabelValues("domain_file")) - before; got != 1 {
		t.Errorf("domain_file failures grew by %v, want 1", got)
	}
}

// A process does not start with a default message it cannot use, or without
// the dict or the locks service.
func TestNewRefusesWhatItCannotUse(t *testing.T) {
	r := newRig(t, "g@example.com")
	r.write("bad.eml", "no header block at all")
	for _, c := range []struct {
		name string
		file string
		d    dict.Dict
		l    locks.Locker
	}{
		{"missing file", filepath.Join(r.dir, "none.eml"), r.dict, r.locker()},
		{"unparsable file", filepath.Join(r.dir, "bad.eml"), r.dict, r.locker()},
		{"missing default", filepath.Join(r.dir, "sub", "%d.eml"), r.dict, r.locker()},
		{"no dict", filepath.Join(r.dir, "%d.eml"), nil, r.locker()},
		{"no locks", filepath.Join(r.dir, "%d.eml"), r.dict, nil},
	} {
		if _, err := New(config.WelcomeConfig{MessageFile: c.file, LockTTL: 30, LockWait: 35}, c.d, c.l); err == nil {
			t.Errorf("%s: started", c.name)
		}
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

// slowInbox loses the welcome lock while the INBOX is being read.
type slowInbox struct {
	mailbox.Box
	l *failingRenewals
}

func (b slowInbox) Folder(name string, flags uint32) (*mailbox.Folder, error) {
	if b.l.out.CompareAndSwap(false, true) {
		time.Sleep(1300 * time.Millisecond)
	}
	return b.Box.Folder(name, flags)
}

// A session whose lock ran out under it writes neither the message nor the
// entry: the other session may already be in. The next open sends it once.
func TestALostLockWritesNothing(t *testing.T) {
	r := newRig(t, "lost@example.com")
	l := &failingRenewals{Locker: r.locker()}
	w, err := New(config.WelcomeConfig{MessageFile: filepath.Join(r.dir, "%d.eml"), LockTTL: 1, LockWait: 2}, r.dict, l)
	if err != nil {
		t.Fatal(err)
	}
	box, cfg := r.open()
	w.Ensure(context.Background(), cfg, slowInbox{Box: box, l: l}, r.info)
	if n := len(r.inbox(box)); n != 0 || r.entry() != "" {
		t.Fatalf("under a lost lock: %d messages, entry %q; want none", n, r.entry())
	}
	l.out.Store(false)
	w.Ensure(context.Background(), cfg, box, r.info)
	if n := len(r.inbox(box)); n != 1 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("next open: %d messages, entry %q; want one, welcomed", n, r.entry())
	}
}

// burnsUID records the save, which gives out the UID, then takes the message
// away and fails: the INBOX's UIDNEXT moved, and no message is there.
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

// An append that fails after the INBOX gave out its UID leaves UIDNEXT at 2
// and the entry pending: the next open sends the message, it is not skipped.
func TestAnAppendThatFailedAfterItsUIDIsRetried(t *testing.T) {
	r := newRig(t, "uid@example.com")
	w := r.welcome()
	inner, cfg := r.open()
	var on atomic.Bool
	on.Store(true)
	w.Ensure(context.Background(), cfg, burnsUID{Box: inner, on: &on}, r.info)
	f, err := inner.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	if f.NextUID < 2 || len(r.inbox(inner)) != 0 || !strings.HasPrefix(r.entry(), "pending ") {
		t.Fatalf("after the failed append: UIDNEXT %d, %d messages, entry %q; want above 1, none, pending", f.NextUID, len(r.inbox(inner)), r.entry())
	}
	on.Store(false)
	w.Ensure(context.Background(), cfg, inner, r.info)
	w.Ensure(context.Background(), cfg, inner, r.info)
	if n := len(r.inbox(inner)); n != 1 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("next opens: %d messages, entry %q; want one, welcomed", n, r.entry())
	}
}

// A process that dies between the append and welcomed leaves pending and the
// message: the next open finds it by its Message-ID and adds no second one.
func TestPendingWithTheMessageThereIsFinished(t *testing.T) {
	r := newRig(t, "crash@example.com")
	w := r.welcome()
	box, cfg := r.open()
	r.dict.failFrom.Store(2) // pending goes through, welcomed does not
	w.Ensure(context.Background(), cfg, box, r.info)
	if n := len(r.inbox(box)); n != 1 || !strings.HasPrefix(r.entry(), "pending ") {
		t.Fatalf("after the lost welcomed: %d messages, entry %q; want one, pending", n, r.entry())
	}
	r.dict.failFrom.Store(0)
	w.Ensure(context.Background(), cfg, box, r.info)
	w.Ensure(context.Background(), cfg, box, r.info)
	if n := len(r.inbox(box)); n != 1 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("next opens: %d messages, entry %q; want still one, welcomed", n, r.entry())
	}
}

// Pending with the message already expunged by the user sends it once more:
// the one case a user sees it twice, accepted (docs-internal#474).
func TestPendingWithTheMessageGoneSendsItAgain(t *testing.T) {
	r := newRig(t, "gone@example.com")
	w := r.welcome()
	box, cfg := r.open()
	r.dict.failFrom.Store(2)
	w.Ensure(context.Background(), cfg, box, r.info)
	r.dict.failFrom.Store(0)
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := box.ExpungeMarked(f, "INBOX", r.inbox(box)); err != nil {
		t.Fatal(err)
	}
	w.Ensure(context.Background(), cfg, box, r.info)
	msgs := r.inbox(box)
	if len(msgs) != 1 || msgs[0].UID < 2 || !strings.HasPrefix(r.entry(), "welcomed ") {
		t.Fatalf("after the user expunged it: %d messages, entry %q; want it sent again under a new UID, welcomed", len(msgs), r.entry())
	}
}

// The Message-ID comes from the user: the same for one user every time, and
// another for another user.
func TestTheMessageIDComesFromTheUser(t *testing.T) {
	a, b := messageID("a@example.com"), messageID("b@example.com")
	if a != messageID("a@example.com") || a == b || !strings.HasPrefix(a, "welcome.") || !strings.HasSuffix(a, "@example.com") {
		t.Errorf("ids %q %q", a, b)
	}
	id, err := headerMessageID(strings.NewReader("Subject: x\r\nmessage-id:  <Welcome.ABC@x>\r\n\r\nMessage-ID: <body@x>\r\n"))
	if err != nil || id != "<welcome.abc@x>" {
		t.Errorf("header id %q %v", id, err)
	}
	if id, _ := headerMessageID(strings.NewReader("Subject: x\r\n\r\nMessage-ID: <body@x>\r\n")); id != "" {
		t.Errorf("an id from the body: %q", id)
	}
}

// A text knows only the user: %u, %n, %d and %% are filled, any other %
// stays as written, and a link escaped as %%d0%bf keeps its bytes.
func TestOnlyTheUserIsFilledIn(t *testing.T) {
	r := newRig(t, "ivan@own.test")
	r.write("own.test.eml", "Subject: Hi %n\n\n%u at %d, host %h, id %i, 100%% done,\n"+
		"https://own.test/%%d0%bf and raw %d0, end %\n")
	got := string(r.welcome().message("ivan@own.test", time.Now()))
	for _, want := range []string{
		"Subject: Hi ivan\r\n",
		"ivan@own.test at own.test, host %h, id %i, 100% done,\r\n",
		"https://own.test/%d0%bf and raw own.test0, end %\r\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if got := string(fill([]byte("%u|%n|%d"), "bare")); got != "bare|bare|" {
		t.Errorf("a user without a domain: %q, want bare|bare|", got)
	}
}
