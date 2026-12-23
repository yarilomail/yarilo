package autoexpunge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

var drivers = []string{"maildir", "sdbox", "mdbox"}

const day = 24 * time.Hour

// rig is one account on one store, its clock at t, its locks in memory.
type rig struct {
	t      *testing.T
	driver string
	box    *mailboxbase.Box
	idx    mailbox.UserIndex
	store  mailbox.UserMailbox
	info   *mailbox.UserInfo
	ops    *mailops.Ops
	locker *countingLocker
	now    time.Time
	skew   time.Duration
}

// countingLocker counts the requests for the user's autoexpunge lock; the
// expunge path's own locks pass through uncounted.
type countingLocker struct {
	locks.Locker
	locks atomic.Int64
	fail  error
}

func (c *countingLocker) Lock(ctx context.Context, resource, owner string, ttl time.Duration) (locks.Lock, error) {
	if strings.HasPrefix(resource, "autoexpunge:") {
		c.locks.Add(1)
	}
	if c.fail != nil {
		return locks.Lock{}, c.fail
	}
	return c.Locker.Lock(ctx, resource, owner, ttl)
}

func newRig(t *testing.T, driver string, opts ...mailboxbase.BoxOption) *rig {
	t.Helper()
	info := &mailbox.UserInfo{Username: "u@example.com", Home: t.TempDir(), Driver: driver}
	var store mailbox.UserMailbox
	switch driver {
	case "maildir":
		store = maildir.New(maildir.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	case "sdbox":
		store = dboxv2.New(dboxv2.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	case "mdbox":
		store = mdbox.New(mdbox.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	idx := fileindex.New(fileindex.WithFsync(mailbox.FsyncNever)).OpenUser(info)
	box := mailboxbase.Open(store, idx, opts...)
	t.Cleanup(box.Close)
	lk := &countingLocker{Locker: lockstest.Server(t)()}
	r := &rig{t: t, driver: driver, box: box, idx: idx, store: store, info: info, locker: lk,
		ops: mailops.New(mailops.Config{Protocol: "test", Locker: lk}, box, info), now: time.Now().Truncate(time.Second),
		skew: time.Minute}
	was := now
	now = func() time.Time { return r.now }
	t.Cleanup(func() { now = was })
	return r
}

// fill makes the folder and saves one message per age, oldest first, each
// with its save date that long before the clock.
func (r *rig) fill(name string, ages ...time.Duration) {
	t := r.t
	t.Helper()
	if ok, _ := r.store.FolderExists(name); !ok {
		if err := r.store.Create(name); err != nil {
			t.Fatal(err)
		}
	}
	f, err := r.idx.OpenFolder(name, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range ages {
		body := fmt.Sprintf("From: a@b\r\nSubject: %s %d\r\n\r\nbody %d\r\n", name, i, i)
		saved, vsize, guid, err := r.store.Save(name, strings.NewReader(body), 0, int64(len(body)), nil, nil, [16]byte{})
		if err != nil {
			t.Fatal(err)
		}
		m := &mailbox.MessageMeta{GUID: guid, Size: uint32(len(body)), VSize: vsize}
		if err := mailboxbase.RecordSaved(r.idx, r.store, f.ID, name, saved, m); err != nil {
			t.Fatal(err)
		}
	}
	// The save dates the ages give, written over the ones the saves took.
	msgs, err := r.box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		t.Fatal(err)
	}
	tails := map[uint32]mailbox.RecordTail{}
	for i, m := range msgs[len(msgs)-len(ages):] {
		tails[m.UID] = mailbox.RecordTail{MapUID: m.MapUID, SaveDate: uint32(r.now.Add(-ages[i]).Unix()), VSize: m.VSize, GUID: m.GUID}
	}
	if _, err := r.idx.(mailbox.TailRepairer).RepairRecordTails(f.ID, tails); err != nil {
		t.Fatal(err)
	}
}

// left is the save ages, in days, of what the folder holds.
func (r *rig) left(name string) []int {
	r.t.Helper()
	f, err := r.box.Folder(name, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	msgs, err := r.box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		r.t.Fatal(err)
	}
	out := []int{}
	for _, m := range msgs {
		out = append(out, int(r.now.Sub(time.Unix(int64(m.SaveDate), 0))/day))
	}
	return out
}

func (r *rig) run(rules ...Rule) Result {
	run := Runner{Box: r.box, Ops: r.ops, Rules: rules, Batch: 1000, StampSkew: r.skew, Locker: r.locker,
		LockOwner: locks.Owner("u@example.com", "test"), LockTTL: 30 * time.Second, Trigger: TriggerCommand}
	return run.Run(context.Background())
}

func sameInts(a, b []int) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

func folderOf(res Result, name string) Folder {
	for _, f := range res.Folders {
		if f.Name == name {
			return f
		}
	}
	return Folder{}
}

// A message older than the folder's age goes; the first younger one ends the
// folder, on every store.
func TestTheAgeRuleRemovesWhatIsOlderThanTheAge(t *testing.T) {
	for _, d := range drivers {
		t.Run(d, func(t *testing.T) {
			r := newRig(t, d)
			r.fill("Trash", 40*day, 35*day, 10*day, 1*day)
			res := r.run(Rule{Name: "Trash", Age: 30 * day})
			if got := r.left("Trash"); !sameInts(got, []int{10, 1}) {
				t.Errorf("Trash holds messages %v days old, want [10 1]", got)
			}
			if f := folderOf(res, "Trash"); f.ByAge != 2 || f.ByCount != 0 || f.Err != nil {
				t.Errorf("the run says %+v, want 2 by age", f)
			}
		})
	}
}

// Above its count a folder loses its oldest, whatever their age.
func TestTheCountRuleKeepsTheNewest(t *testing.T) {
	for _, d := range drivers {
		t.Run(d, func(t *testing.T) {
			r := newRig(t, d)
			r.fill("Junk", 5*day, 4*day, 3*day, 2*day, 1*day)
			res := r.run(Rule{Name: "Junk", MaxMails: 2})
			if got := r.left("Junk"); !sameInts(got, []int{2, 1}) {
				t.Errorf("Junk holds %v, want [2 1]", got)
			}
			if f := folderOf(res, "Junk"); f.ByCount != 3 || f.ByAge != 0 {
				t.Errorf("the run says %+v, want 3 by count", f)
			}
		})
	}
}

// With both, the count goes first and the age takes over below it.
func TestBothRulesTakeTheCountThenTheAge(t *testing.T) {
	for _, d := range drivers {
		t.Run(d, func(t *testing.T) {
			r := newRig(t, d)
			r.fill("Trash", 50*day, 45*day, 40*day, 10*day, 1*day)
			res := r.run(Rule{Name: "Trash", Age: 30 * day, MaxMails: 4})
			if got := r.left("Trash"); !sameInts(got, []int{10, 1}) {
				t.Errorf("Trash holds %v, want [10 1]", got)
			}
			if f := folderOf(res, "Trash"); f.ByCount != 1 || f.ByAge != 2 {
				t.Errorf("the run says %+v, want 1 by count and 2 by age", f)
			}
		})
	}
}

// A folder renamed into a rule's place keeps old mail until the rename is as
// old as the age; a stamp further ahead than a minute is not trusted.
func TestARenamedFolderKeepsItsMailUntilTheRenameIsOld(t *testing.T) {
	for _, d := range drivers {
		t.Run(d, func(t *testing.T) {
			r := newRig(t, d)
			r.fill("Old", 40*day, 35*day)
			if err := r.box.Rename("Old", "Trash"); err != nil {
				t.Fatal(err)
			}
			rule := Rule{Name: "Trash", Age: 30 * day}
			if r.run(rule); len(r.left("Trash")) != 2 {
				t.Fatalf("a folder renamed now lost mail: %v", r.left("Trash"))
			}
			f, err := r.box.Folder("Trash", 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.box.SetRenameStamp(f.ID, uint32(r.now.Add(2*time.Hour).Unix())); err != nil {
				t.Fatal(err)
			}
			if r.run(rule); len(r.left("Trash")) != 0 {
				t.Errorf("a rename stamp two hours ahead was trusted: %v left", r.left("Trash"))
			}
			r.fill("Trash", 40*day)
			if err := r.box.SetRenameStamp(f.ID, uint32(r.now.Add(-31*day).Unix())); err != nil {
				t.Fatal(err)
			}
			if r.run(rule); len(r.left("Trash")) != 0 {
				t.Errorf("a rename older than the age still kept mail: %v", r.left("Trash"))
			}
		})
	}
}

// A mask stands for every folder it matches, and no other.
func TestAMaskCoversTheFoldersItMatches(t *testing.T) {
	r := newRig(t, "maildir")
	for _, name := range []string{"Archive", "Arch", "Archive2020", "Other"} {
		r.fill(name, 40*day)
	}
	r.run(Rule{Name: "Arch*", Age: 30 * day})
	for name, want := range map[string]int{"Archive": 0, "Arch": 0, "Archive2020": 0, "Other": 1} {
		if got := len(r.left(name)); got != want {
			t.Errorf("%s holds %d, want %d", name, got, want)
		}
	}
	for mask, cases := range map[string]map[string]bool{
		"Arch?":  {"Archi": true, "Arch": false, "Archiv": false},
		"*2020":  {"Archive/2020": true, "2021": false},
		"A*e*0":  {"Archive2020": true, "Arch": false},
		"Trash":  {"Trash": true, "Trash2": false},
		"**":     {"": true, "x": true},
		"T?a*h*": {"Trash": true, "Trish": false},
	} {
		for name, want := range cases {
			if got := globMatch(mask, name); got != want {
				t.Errorf("mask %q on %q: %v, want %v", mask, name, got, want)
			}
		}
	}
}

// A configured folder that is not there is passed over, made by nobody.
func TestAFolderThatIsNotThereIsNoError(t *testing.T) {
	r := newRig(t, "sdbox")
	res := r.run(Rule{Name: "Nowhere", Age: day}, Rule{Name: "Gone*", MaxMails: 1})
	if len(res.Folders) != 0 || res.Busy {
		t.Errorf("a missing folder answered %+v", res)
	}
	if ok, _ := r.store.FolderExists("Nowhere"); ok {
		t.Error("the run made the folder")
	}
}

// The rule is the administrator's: an ACL that forbids the user to expunge
// the folder does not keep its mail.
func TestAnACLForbiddingExpungeIsIgnored(t *testing.T) {
	r := newRig(t, "maildir")
	r.fill("Trash", 40*day)
	st := acl.New(r.info.Home, "", "maildir", "/", "", r.info.Username, r.info.Username, acl.Policy{}, nil)
	id, err := mailbox.ParseIdentifier("user=" + r.info.Username)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set("Trash", mailbox.ACL{{Identifier: id, Rights: "lrs"}}); err != nil {
		t.Fatal(err)
	}
	r.run(Rule{Name: "Trash", Age: 30 * day})
	if got := r.left("Trash"); len(got) != 0 {
		t.Errorf("the ACL kept %v", got)
	}
}

// The check runs before the lock: a folder with nothing due costs no lock
// request, and one run with work in two folders takes one.
func TestTheCheckFindingNothingTakesNoLock(t *testing.T) {
	r := newRig(t, "maildir")
	r.fill("Trash", 1*day)
	r.fill("Junk", 2*day, 1*day)
	if res := r.run(Rule{Name: "Trash", Age: 30 * day}, Rule{Name: "Junk", MaxMails: 5}); len(res.Folders) != 0 {
		t.Fatalf("nothing due answered %+v", res)
	}
	if n := r.locker.locks.Load(); n != 0 {
		t.Errorf("nothing due made %d lock requests, want 0", n)
	}
	r.fill("Trash", 40*day)
	r.fill("Junk", 1*day, 1*day, 1*day, 1*day)
	r.run(Rule{Name: "Trash", Age: 30 * day}, Rule{Name: "Junk", MaxMails: 5})
	if n := r.locker.locks.Load(); n != 1 {
		t.Errorf("two folders with work made %d lock requests, want 1", n)
	}
}

// Another process at the user's rules: the run leaves them to it. A lock
// service that fails does not stop the work, as the reference's lock file.
func TestAUserAnotherProcessHoldsIsLeftToIt(t *testing.T) {
	r := newRig(t, "mdbox")
	r.fill("Trash", 40*day)
	held, err := r.locker.Locker.Lock(locks.WithSite(context.Background(), "test"), locks.AutoexpungeKey(r.info.Username), locks.Owner("other@example.com", "1"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res := r.run(Rule{Name: "Trash", Age: 30 * day}); !res.Busy || len(r.left("Trash")) != 1 {
		t.Errorf("a held user answered %+v with %v left", res, r.left("Trash"))
	}
	if err := r.locker.Locker.Unlock(locks.WithSite(context.Background(), "test"), held.ID); err != nil {
		t.Fatal(err)
	}
	r.locker.fail = errors.New("locks service down")
	if res := r.run(Rule{Name: "Trash", Age: 30 * day}); res.Busy || len(r.left("Trash")) != 0 {
		t.Errorf("a failing lock service answered %+v with %v left", res, r.left("Trash"))
	}
}

// A folder above the batch empties over several commits.
func TestAFolderAboveTheBatchGoesOverSeveralCommits(t *testing.T) {
	r := newRig(t, "sdbox")
	r.fill("Trash", 40*day, 39*day, 38*day, 37*day, 36*day)
	var sizes []int
	was := batchRead
	batchRead = func(_ string, msgs []*mailbox.MessageMeta) { sizes = append(sizes, len(msgs)) }
	t.Cleanup(func() { batchRead = was })
	run := Runner{Box: r.box, Ops: r.ops, Rules: []Rule{{Name: "Trash", Age: 30 * day}}, Batch: 2, Trigger: TriggerLMTP}
	res := run.Run(context.Background())
	if fmt.Sprint(sizes) != "[2 2 1 0]" || len(r.left("Trash")) != 0 || res.Expunged() != 5 {
		t.Errorf("batches %v, %v left, %d expunged; want [2 2 1 0], none, 5", sizes, r.left("Trash"), res.Expunged())
	}
}

// A message another session expunged after the batch was read is passed over,
// and the rest of the batch still goes.
func TestAMessageExpungedMeanwhileIsPassedOver(t *testing.T) {
	for _, d := range drivers {
		t.Run(d, func(t *testing.T) {
			r := newRig(t, d)
			r.fill("Trash", 40*day, 39*day, 38*day)
			was := batchRead
			batchRead = func(name string, msgs []*mailbox.MessageMeta) {
				if len(msgs) != 3 {
					return
				}
				f, err := r.box.Folder(name, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := r.ops.ExpungeMarked(r.box, f, name, msgs[1:2]); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { batchRead = was })
			res := r.run(Rule{Name: "Trash", Age: 30 * day})
			if got := r.left("Trash"); len(got) != 0 {
				t.Errorf("%v left", got)
			}
			if f := folderOf(res, "Trash"); f.Err != nil || f.ByAge != 2 {
				t.Errorf("the run says %+v, want 2 by age and no error", f)
			}
		})
	}
}

// The sessions with the folder open are told, as of any expunge.
func TestTheSessionsAreToldOfWhatWent(t *testing.T) {
	r := newRig(t, "maildir")
	r.fill("Trash", 40*day)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	evs, err := r.locker.Subscribe(ctx, locks.AccountKey(r.info.Username))
	if err != nil {
		t.Fatal(err)
	}
	r.run(Rule{Name: "Trash", Age: 30 * day})
	select {
	case ev := <-evs:
		if ev.Type != locks.EventExpunged {
			t.Errorf("first event %v, want expunged", ev.Type)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no session was told")
	}
}

// Nothing starts once the process is shutting down, and no rules is no work.
func TestNothingRunsWhileTheProcessStops(t *testing.T) {
	r := newRig(t, "maildir")
	r.fill("Trash", 40*day)
	ctx, cancel := context.WithCancel(context.Background())
	StopOn(ctx)
	t.Cleanup(func() { stopping.Store(false); procCtx.Store(nil) })
	if Context() != ctx {
		t.Error("Context is not the process's")
	}
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for !Stopping() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if res := r.run(Rule{Name: "Trash", Age: 30 * day}); len(res.Folders) != 0 || len(r.left("Trash")) != 1 {
		t.Errorf("a stopping process ran the rules: %+v", res)
	}
	stopping.Store(false)
	if res := r.run(); len(res.Folders) != 0 {
		t.Errorf("no rules answered %+v", res)
	}
}

func TestRulesAreTheEntriesThatCarryOne(t *testing.T) {
	got := Rules(map[string]mailbox.AutoMailbox{
		"Trash":  {Auto: mailbox.AutoSubscribe, Autoexpunge: 30 * day},
		"Sent":   {Auto: mailbox.AutoSubscribe},
		"Arch*":  {AutoexpungeMaxMails: 10},
		"Drafts": {},
	})
	if fmt.Sprint(got) != fmt.Sprint([]Rule{{Name: "Arch*", MaxMails: 10}, {Name: "Trash", Age: 30 * day}}) {
		t.Errorf("rules %v", got)
	}
}

// A rename time up to the skew ahead of the clock is trusted, one second more
// is not; with no skew any time ahead is not.
func TestARenameStampAheadIsTrustedUpToTheSkew(t *testing.T) {
	for _, tc := range []struct {
		name  string
		skew  time.Duration
		ahead time.Duration
		kept  bool
	}{
		{"at the skew", time.Minute, 60 * time.Second, true},
		{"past the skew", time.Minute, 61 * time.Second, false},
		{"no skew, now", 0, 0, true},
		{"no skew, one second ahead", 0, time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, "maildir")
			r.skew = tc.skew
			r.fill("Trash", 40*day)
			f, err := r.box.Folder("Trash", 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.box.SetRenameStamp(f.ID, uint32(r.now.Add(tc.ahead).Unix())); err != nil {
				t.Fatal(err)
			}
			r.run(Rule{Name: "Trash", Age: 30 * day})
			if kept := len(r.left("Trash")) == 1; kept != tc.kept {
				t.Errorf("a stamp %v ahead with skew %v kept the mail: %v, want %v", tc.ahead, tc.skew, kept, tc.kept)
			}
		})
	}
}

// A folder deleted while its rule runs is no warning on any store: the log
// holds no WARN or ERROR, and a run that reports the folder reports it gone and
// counts it. sdbox and mdbox find nothing to remove; maildir's expunge hold
// fails on a lock file that went with the folder.
func TestAFolderDeletedDuringTheRunIsNoWarning(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	for _, k := range boxKinds {
		for _, d := range drivers {
			t.Run(k.name+"/"+d, func(t *testing.T) {
				r := newRig(t, d, k.opts("Trash")...)
				r.fill("Trash", 40*day, 39*day)
				was := batchRead
				batchRead = func(name string, _ []*mailbox.MessageMeta) {
					if err := r.box.Delete(name); err != nil {
						t.Fatal(err)
					}
				}
				t.Cleanup(func() { batchRead = was })
				before := folderGoneCount(t, mailboxbase.FolderGoneAutoexpunge)
				buf.Reset()
				res := r.run(Rule{Name: "Trash", Age: 30 * day})
				f := folderOf(res, "Trash")
				if f.Err != nil && !errors.Is(f.Err, mailbox.ErrFolderGone) {
					t.Errorf("the run says %+v, want the folder gone or nothing", f)
				}
				want := 0.0
				if f.Err != nil {
					want = 1
				}
				if got := folderGoneCount(t, mailboxbase.FolderGoneAutoexpunge) - before; got != want {
					t.Errorf("counted %v, want %v", got, want)
				}
				if d == "maildir" && f.Err == nil {
					t.Errorf("maildir reported no error: the hold path this test is for was not reached")
				}
				if l := buf.String(); strings.Contains(l, "level=WARN") || strings.Contains(l, "level=ERROR") {
					t.Errorf("warned:\n%s", l)
				}
			})
		}
	}
}

// configured is a box that makes the named folders on access, as a namespace
// with auto: create does: asking it whether a folder exists can make it.
func configured(names ...string) []mailboxbase.BoxOption {
	m := map[string]mailbox.AutoMailbox{}
	for _, n := range names {
		m[n] = mailbox.AutoMailbox{Auto: mailbox.AutoCreate}
	}
	return []mailboxbase.BoxOption{mailboxbase.WithAuto(mailboxbase.Auto{Mailboxes: m})}
}

// boxKinds are the boxes every folder-gone test runs on: a plain one, and one
// where the folder is configured.
var boxKinds = []struct {
	name string
	opts func(folder string) []mailboxbase.BoxOption
}{
	{"plain", func(string) []mailboxbase.BoxOption { return nil }},
	{"configured", func(f string) []mailboxbase.BoxOption { return configured(f) }},
}

// folderGoneCount reads the folder-gone counter of site from the registry.
func folderGoneCount(t *testing.T, site string) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "yarilo_mailbox_folder_gone_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "site" && l.GetValue() == site {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// A folder the check could not read is no warning when the folder is gone,
// told by the error or by the folder no longer being there; any other error
// is.
func TestACheckThatMetAGoneFolderIsNoWarning(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	for _, k := range boxKinds {
		for _, d := range drivers {
			t.Run(k.name+"/"+d, func(t *testing.T) { checkMetAGoneFolder(t, &buf, newRig(t, d, k.opts("Nope")...)) })
		}
	}
}

// checkMetAGoneFolder runs the three cases on r's box; the configured box
// must not make the folder it is asked about.
func checkMetAGoneFolder(t *testing.T, buf *bytes.Buffer, r *rig) {
	r.fill("Trash", 40*day)
	run := Runner{Box: r.box, Trigger: TriggerCommand}
	for _, tc := range []struct {
		name, folder string
		err          error
		gone         bool
	}{
		{"the error says gone", "Trash", fmt.Errorf("open: %w", &mailbox.FolderGoneError{Folder: "Trash"}), true},
		{"the folder is not there", "Nope", errors.New("open .Nope/yarilo-uidlist.lock: no such file or directory"), true},
		{"the folder is there", "Trash", errors.New("index: read failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := folderGoneCount(t, mailboxbase.FolderGoneAutoexpungeCheck)
			buf.Reset()
			f := run.failed("u@example.com", tc.folder, tc.err)
			if errors.Is(f.Err, mailbox.ErrFolderGone) != tc.gone {
				t.Errorf("err %v, want gone=%v", f.Err, tc.gone)
			}
			want := 0.0
			if tc.gone {
				want = 1
			}
			if got := folderGoneCount(t, mailboxbase.FolderGoneAutoexpungeCheck) - before; got != want {
				t.Errorf("counted %v, want %v", got, want)
			}
			if strings.Contains(buf.String(), "level=WARN") == tc.gone {
				t.Errorf("logged:\n%s", buf.String())
			}
			if ok, _ := r.store.FolderExists("Nope"); ok {
				t.Error("the check made the folder it asked about")
			}
		})
	}
}
