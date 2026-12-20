package lmtp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// acctChild, set to "root|driver|writer|count|socket", makes this test a
// writer in a child process: deliveries from processes of their own, as LMTP
// pods are, holding their locks through one lock service as they do.
const acctChild = "YARILO_ACCOUNTING_CHILD"

const (
	acctWriters   = 2
	acctPerWriter = 150 // with the others, the folder crosses its first chunks
	acctOthers    = 40
)

var acctIDRe = regexp.MustCompile(`Message-ID: <([^>]+)>`)

// acctMessage is message id's whole text: its body is its own, so a record
// that reads another message's file shows by hash.
func acctMessage(id string) string {
	return fmt.Sprintf("Message-ID: <%s>\r\nSubject: %s\r\n\r\n%s\r\n", id, id, strings.Repeat(id+" ", 12))
}

type acctFolder struct {
	d        costDriver
	resolver *mailbox.Resolver
	info     *mailbox.UserInfo
	locker   locks.Locker
}

// acctOptions is costOptions with the store, the index and the server holding
// their locks through the lock service, as a deployment of several processes
// must: without it a store's in-process mutex is all that excludes.
func acctOptions(a *acctFolder) Options {
	var store mailbox.MailboxBackend
	switch a.d.name {
	case "maildir":
		store = maildir.New(maildir.WithFsync(mailbox.FsyncNever))
	case "sdbox":
		store = dboxv2.New(dboxv2.WithFsync(mailbox.FsyncNever), dboxv2.WithLocker(a.locker))
	case "mdbox":
		store = mdbox.New(mdbox.WithFsync(mailbox.FsyncNever), mdbox.WithLogRotation(32<<10, 1<<20, 0), mdbox.WithLocker(a.locker))
	}
	return testOpts(Options{
		Mailbox: store, Index: fileindex.New(fileindex.WithFsync(mailbox.FsyncNever),
			fileindex.WithLogCompaction(32<<10, 1<<20, 0), fileindex.WithLocker(a.locker)),
		Resolver: a.resolver, QuotaEngine: true, Locker: a.locker,
		Threads: threads.NewRecorder(threads.NewCache(time.Minute)),
	})
}

func dialAcctLocks(t *testing.T, sock string) locks.Locker {
	t.Helper()
	c, err := locks.NewClient(context.Background(), locks.DialUnix(sock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func openAcctFolder(t *testing.T, root, sock string, d costDriver) *acctFolder {
	t.Helper()
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n", DefaultQuotaRules: []string{"*:storage=10G"}}
	info, err := resolver.UserInfo("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	info.Driver = d.name
	return &acctFolder{d: d, resolver: resolver, info: info, locker: dialAcctLocks(t, sock)}
}

// open gives a session of its own on the folder: its box, its index, its ops.
func (a *acctFolder) open(t *testing.T) (*mailboxbase.Box, mailbox.UserMailbox, mailbox.UserIndex, *mailops.Ops) {
	t.Helper()
	s := &session{opts: acctOptions(a)}
	box := s.opts.Mailbox.OpenUser(a.info)
	if err := box.Init(); err != nil {
		t.Fatal(err)
	}
	ui := s.opts.Index.OpenUser(a.info)
	t.Cleanup(func() { box.Close(); ui.Close() }) //nolint:errcheck
	mbox := mailboxbase.Open(box, ui)
	return mbox, box, ui, mailops.NewDelivery(s.mailopsConfig(), mbox, a.info)
}

// deliverAs is one LMTP delivery of message id: an error here is what the
// server answers with a 4xx, success what it answers 250 for.
func deliverAs(ops *mailops.Ops, mbox *mailboxbase.Box, user, id string) (uint32, error) {
	raw := acctMessage(id)
	uid, _, _, err := deliverOne(ops, mbox, "INBOX", strings.NewReader(raw), int64(len(raw)), user, "s@x", nil)
	return uid, err
}

func runAcctWriter(t *testing.T, spec string) {
	parts := strings.Split(spec, "|")
	if len(parts) != 5 {
		t.Fatalf("bad %s: %q", acctChild, spec)
	}
	var d costDriver
	for _, c := range costDrivers {
		if c.name == parts[1] {
			d = c
		}
	}
	count, _ := strconv.Atoi(parts[3])
	a := openAcctFolder(t, parts[0], parts[4], d)
	mbox, _, _, ops := a.open(t)
	accepted, err := os.OpenFile(filepath.Join(parts[0], "accepted-"+parts[2]), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer accepted.Close() //nolint:errcheck
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("w%s-%d@acct", parts[2], i)
		if _, err := deliverAs(ops, mbox, a.info.Username, id); err != nil {
			t.Logf("delivery %s refused: %v", id, err)
			continue
		}
		if _, err := accepted.WriteString(id + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

// Several processes deliver into one folder while a session selects it, sets
// flags and expunges other messages in it, and, on maildir, a third party
// reconciles it whole and one arrival waits in new/ from before. Every message
// the server accepted is in the folder exactly once, with its own body, and
// the index and the store agree on what the folder holds (#2941).
func TestEveryAcceptedDeliveryIsInTheFolderOnce(t *testing.T) {
	if spec := os.Getenv(acctChild); spec != "" {
		runAcctWriter(t, spec)
		return
	}
	if testing.Short() {
		t.Skip("delivers from child processes")
	}
	for _, d := range costDrivers {
		t.Run(d.name, func(t *testing.T) {
			root := t.TempDir()
			sock := lockstest.ServerSocket(t)
			a := openAcctFolder(t, root, sock, d)
			mbox, box, ui, ops := a.open(t)

			// The others: the session's to flag and expunge while the writers run.
			others := make(map[uint32]string, acctOthers)
			for i := 0; i < acctOthers; i++ {
				id := fmt.Sprintf("other-%d@acct", i)
				uid, err := deliverAs(ops, mbox, a.info.Username, id)
				if err != nil {
					t.Fatal(err)
				}
				others[uid] = id
			}
			want := map[string]bool{}
			if d.name == "maildir" {
				// One arrival from before, left in new/ by another MDA: the
				// writers' deliveries take it in, once.
				const id = "mda-1@acct"
				if err := os.WriteFile(filepath.Join(a.info.Home, "Maildir", "new", "1700008000.M1P1.mda"), []byte(acctMessage(id)), 0o600); err != nil {
					t.Fatal(err)
				}
				want[id] = true
			}

			done := make(chan error, acctWriters)
			for w := 0; w < acctWriters; w++ {
				child := exec.CommandContext(t.Context(), os.Args[0],
					"-test.run=^TestEveryAcceptedDeliveryIsInTheFolderOnce$", "-test.count=1")
				child.Env = append(os.Environ(), fmt.Sprintf("%s=%s|%s|%d|%d|%s", acctChild, root, d.name, w, acctPerWriter, sock))
				go func() {
					out, err := child.CombinedOutput()
					if err != nil {
						err = fmt.Errorf("%w\n%s", err, out)
					}
					done <- err
				}()
			}

			full, hasFull := mailbox.Driver(box).(interface {
				ReconcileIndex(mailbox.Box, mailbox.UserIndex, *mailbox.Folder) (mailbox.SyncStats, error)
			})
			expunged := map[uint32]bool{}
			running := acctWriters
			for round := 0; running > 0; round++ {
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("a writer failed: %v", err)
					}
					running--
					continue
				default:
				}
				f, err := mbox.Folder("INBOX", 0)
				if err != nil {
					t.Fatalf("select: %v", err)
				}
				if hasFull && round%3 == 0 {
					if _, err := full.ReconcileIndex(mbox, ui, f); err != nil {
						t.Fatalf("full reconcile: %v", err)
					}
				}
				msgs, err := ui.GetMessages(f.ID, mailbox.SeqSet{})
				if err != nil {
					t.Fatal(err)
				}
				var flag, drop []*mailbox.MessageMeta
				for _, m := range msgs {
					if _, other := others[m.UID]; !other || expunged[m.UID] {
						continue
					}
					switch {
					case len(drop) == 0 && int(m.UID)%2 == round%2:
						drop = append(drop, m)
					case len(flag) < 3:
						flag = append(flag, m)
					}
				}
				if len(flag) > 0 {
					if _, err := ops.SetFlags(mbox, f, flag, mailbox.FlagsUpdate{Flags: []string{`\Seen`}, Mode: mailbox.FlagsAdd}); err != nil {
						t.Fatalf("store: %v", err)
					}
				}
				if len(drop) > 0 {
					removed, _, err := ops.ExpungeMarked(mbox, f, "INBOX", drop)
					if err != nil {
						t.Fatalf("expunge: %v", err)
					}
					for _, m := range removed {
						expunged[m.UID] = true
					}
				}
			}

			for w := 0; w < acctWriters; w++ {
				for _, id := range readLines(t, filepath.Join(root, fmt.Sprintf("accepted-%d", w))) {
					want[id] = true
				}
			}
			for uid, id := range others {
				if !expunged[uid] {
					want[id] = true
				}
			}

			records := verifyAccount(t, mbox, box, ui, want)
			if d.name == "maildir" {
				listNamesEachUIDOnce(t, filepath.Join(a.info.Home, "Maildir", maildir.UIDListFileName))
			}
			t.Logf("%s: %d accepted messages in the folder, %d others expunged, %d records", d.name, len(want), len(expunged), records)
		})
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// verifyAccount checks that the folder holds every message in want exactly
// once, each record reading its own body, nothing else, and that the store
// and the index count the same messages. It returns the records.
func verifyAccount(t *testing.T, mbox *mailboxbase.Box, box mailbox.UserMailbox, ui mailbox.UserIndex, want map[string]bool) int {
	t.Helper()
	full, hasFull := mailbox.Driver(box).(interface {
		ReconcileIndex(mailbox.Box, mailbox.UserIndex, *mailbox.Folder) (mailbox.SyncStats, error)
	})
	f, err := mbox.Folder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	if hasFull {
		if _, err := full.ReconcileIndex(mbox, ui, f); err != nil {
			t.Fatal(err)
		}
	}
	msgs, err := ui.GetMessages(f.ID, mailbox.SeqSet{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]uint32{}
	for _, m := range msgs {
		rc, err := mbox.OpenMessage("INBOX", m)
		if err != nil {
			t.Errorf("uid %d: its body cannot be read: %v", m.UID, err)
			continue
		}
		body, err := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		if err != nil {
			t.Fatal(err)
		}
		match := acctIDRe.FindSubmatch(body)
		if match == nil {
			t.Errorf("uid %d: a body with no id: %q", m.UID, body)
			continue
		}
		id := string(match[1])
		if sha256.Sum256(body) != sha256.Sum256([]byte(acctMessage(id))) {
			t.Errorf("uid %d: the body of %s is not its own", m.UID, id)
		}
		if was, twice := seen[id]; twice {
			t.Errorf("%s is in the folder twice, uids %d and %d", id, was, m.UID)
		}
		seen[id] = m.UID
	}
	for id := range want {
		if _, ok := seen[id]; !ok {
			t.Errorf("%s was accepted and is not in the folder", id)
		}
	}
	for id, uid := range seen {
		if !want[id] {
			t.Errorf("uid %d holds %s, which was expunged or never accepted", uid, id)
		}
	}
	// mdbox keeps an expunged body until a purge drops it: what the store
	// holds is compared once it has.
	if p, ok := box.(interface {
		Purge() (mdbox.PurgeStats, error)
	}); ok {
		if _, err := p.Purge(); err != nil {
			t.Fatal(err)
		}
	}
	scanned, err := box.(interface {
		Scan(string) ([]mailbox.ScanRecord, error)
	}).Scan("INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if len(scanned) != len(msgs) {
		t.Errorf("the store holds %d messages and the index %d records", len(scanned), len(msgs))
	}
	return len(msgs)
}

// One process, one folder: deliveries from several goroutines, a full
// reconcile that ranges over the list map, and an expunge, all at once on one
// store. The list cache now answers lookups without lending its map, so this
// is where a lookup and a change could meet; the race detector watches it,
// and the account at the end says nothing was lost or doubled (#2941).
func TestTheListCacheHoldsUnderDeliveriesReconcileAndExpunge(t *testing.T) {
	if testing.Short() {
		t.Skip("delivers a few hundred messages")
	}
	d := costDrivers[0]
	a := openAcctFolder(t, t.TempDir(), lockstest.ServerSocket(t), d)
	mbox, box, ui, ops := a.open(t)
	others := make(map[uint32]string, acctOthers)
	for i := 0; i < acctOthers; i++ {
		id := fmt.Sprintf("other-%d@acct", i)
		uid, err := deliverAs(ops, mbox, a.info.Username, id)
		if err != nil {
			t.Fatal(err)
		}
		others[uid] = id
	}
	s := &session{opts: acctOptions(a)}
	full := mailbox.Driver(box).(interface {
		ReconcileIndex(mailbox.Box, mailbox.UserIndex, *mailbox.Folder) (mailbox.SyncStats, error)
	})

	const writers, each = 3, 60
	var wg sync.WaitGroup
	accepted := make(chan string, writers*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wops := mailops.NewDelivery(s.mailopsConfig(), mbox, a.info)
			for i := 0; i < each; i++ {
				id := fmt.Sprintf("g%d-%d@acct", w, i)
				if _, err := deliverAs(wops, mbox, a.info.Username, id); err != nil {
					t.Errorf("delivery %s: %v", id, err)
					continue
				}
				accepted <- id
			}
		}()
	}
	stop := make(chan struct{})
	var side sync.WaitGroup
	side.Add(2)
	go func() {
		defer side.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			f, err := mbox.Folder("INBOX", 0)
			if err == nil {
				_, err = full.ReconcileIndex(mbox, ui, f)
			}
			if err != nil {
				t.Errorf("full reconcile: %v", err)
				return
			}
		}
	}()
	expunged := make(map[uint32]bool)
	go func() {
		defer side.Done()
		eops := mailops.NewDelivery(s.mailopsConfig(), mbox, a.info)
		for uid := range others {
			select {
			case <-stop:
				return
			default:
			}
			f, err := mbox.Folder("INBOX", 0)
			if err != nil {
				t.Errorf("select: %v", err)
				return
			}
			msgs, err := ui.GetMessages(f.ID, mailbox.SeqSet{{From: uid, To: uid}})
			if err != nil || len(msgs) != 1 {
				t.Errorf("other %d: %v %d", uid, err, len(msgs))
				return
			}
			removed, _, err := eops.ExpungeMarked(mbox, f, "INBOX", msgs)
			if err != nil {
				t.Errorf("expunge: %v", err)
				return
			}
			for _, m := range removed {
				expunged[m.UID] = true
			}
		}
	}()
	wg.Wait()
	close(stop)
	side.Wait()
	close(accepted)

	want := map[string]bool{}
	for id := range accepted {
		want[id] = true
	}
	for uid, id := range others {
		if !expunged[uid] {
			want[id] = true
		}
	}
	records := verifyAccount(t, mbox, box, ui, want)
	t.Logf("%d accepted, %d others expunged, %d records", len(want), len(expunged), records)
}

// listNamesEachUIDOnce checks that no uid in the folder's list names two files:
// two messages under one uid is what a uid given twice leaves (#2941).
func listNamesEachUIDOnce(t *testing.T, path string) {
	t.Helper()
	owner := map[string]string{}
	for _, line := range readLines(t, path) {
		if strings.HasPrefix(line, "3 V") {
			continue
		}
		sep := strings.Index(line, " :")
		if sep < 0 {
			continue
		}
		uid := strings.Fields(line[:sep])[0]
		base, _, _ := strings.Cut(line[sep+2:], ":2,")
		if was, ok := owner[uid]; ok && was != base {
			t.Errorf("uid %s names %s and %s", uid, was, base)
		}
		owner[uid] = base
	}
}
