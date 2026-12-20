package lmtp

import (
	"fmt"
	"runtime"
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
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The full delivery path at two folder sizes, as the index rows measure the
// index alone: the bytes one delivery allocates, through LMTPData with the
// quota and threads on, grow by at most costNoise a folder message (#2621).
const (
	costSmall = 2000
	costLarge = 10000
	costNoise = 32
)

// costExpectedFail marks the drivers whose delivery still reads something
// whole, by issue. A marked driver that starts passing fails, so the fix that
// frees it drops its mark.
var costExpectedFail = map[string]string{}

type costDriver struct {
	name string
	new  func() mailbox.MailboxBackend
}

var costDrivers = []costDriver{
	{"maildir", func() mailbox.MailboxBackend { return maildir.New(maildir.WithFsync(mailbox.FsyncNever)) }},
	{"sdbox", func() mailbox.MailboxBackend { return dboxv2.New(dboxv2.WithFsync(mailbox.FsyncNever)) }},
	{"mdbox", func() mailbox.MailboxBackend {
		return mdbox.New(mdbox.WithFsync(mailbox.FsyncNever), mdbox.WithLogRotation(32<<10, 1<<20, 0))
	}},
}

func costMessage(i int) string {
	refs := ""
	if i%3 != 0 {
		refs = fmt.Sprintf("In-Reply-To: <m%d@x>\r\n", i-i%3)
	}
	return fmt.Sprintf("Message-ID: <m%d@x>\r\n%sSubject: s %d\r\n\r\n%s\r\n", i, refs, i, strings.Repeat("body text ", 20))
}

// costOptions folds the journal at 32 KiB with no wait, so a folder filled in
// seconds carries the short tail a folder in use does: what opening costs
// with the tail is the index rows' to bound, not this one's.
func costOptions(d costDriver, resolver *mailbox.Resolver) Options {
	return testOpts(Options{
		Mailbox: d.new(), Index: fileindex.New(fileindex.WithFsync(mailbox.FsyncNever),
			fileindex.WithLogCompaction(32<<10, 1<<20, 0)),
		Resolver: resolver, QuotaEngine: true,
		Threads: threads.NewRecorder(threads.NewCache(time.Minute)),
	})
}

// costFolder is one driver's folder, filled through one open mailbox with
// conversations recorded, then measured by one delivery.
type costFolder struct {
	d        costDriver
	resolver *mailbox.Resolver
	info     *mailbox.UserInfo
	n        int // messages the folder holds
}

func newCostFolder(t *testing.T, d costDriver) *costFolder {
	t.Helper()
	resolver := &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n", DefaultQuotaRules: []string{"*:storage=10G"}}
	info, err := resolver.UserInfo("alice@example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	info.Driver = d.name
	return &costFolder{d: d, resolver: resolver, info: info}
}

// fillAll fills every folder to its size at once, and fails on the first error.
func fillAll(t *testing.T, folders []*costFolder, sizes map[*costFolder]int) {
	t.Helper()
	errs := make([]error, len(folders))
	var wg sync.WaitGroup
	for i, f := range folders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = f.fillTo(sizes[f])
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// fillTo delivers into the folder until it holds n messages, then merges the
// thread log, as a merge leaves it: what a delivery reads of it is bounded by
// threading_tail_size, and not the folder's to measure.
func (f *costFolder) fillTo(n int) error {
	fill := &session{opts: costOptions(f.d, f.resolver)}
	box := fill.opts.Mailbox.OpenUser(f.info)
	if err := box.Init(); err != nil {
		return err
	}
	ui := fill.opts.Index.OpenUser(f.info)
	mbox := mailboxbase.Open(box, ui)
	ops := mailops.NewDelivery(fill.mailopsConfig(), mbox, f.info)
	for ; f.n < n; f.n++ {
		raw := costMessage(f.n)
		if _, _, _, err := deliverOne(ops, mbox, "INBOX", strings.NewReader(raw), int64(len(raw)), f.info.Username, "s@x", nil); err != nil {
			return fmt.Errorf("%s fill %d: %w", f.d.name, f.n, err)
		}
	}
	box.Close() //nolint:errcheck
	ui.Close()  //nolint:errcheck
	return threads.MergeStore(threads.PathFor(f.info), func(fn func() error) error { return fn() })
}

// measure makes one delivery as the first of a process: no parse of a base
// cached, a thread cache of its own. It returns what that one allocates.
func (f *costFolder) measure(t *testing.T) uint64 {
	t.Helper()
	d, info := f.d, f.info
	fileindex.DropBaseImages()
	// As RCPT TO left it from the userdb: the driver is the user's.
	s := &session{opts: costOptions(d, f.resolver), from: "s@x", rcpts: []string{info.Username},
		rcptUserInfo: map[string]*mailbox.UserInfo{info.Username: info}}
	raw := costMessage(f.n)
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	sink := &statusSink{}
	if err := s.LMTPData(strings.NewReader(raw), sink); err != nil {
		t.Fatalf("%s: LMTPData: %v", d.name, err)
	}
	runtime.ReadMemStats(&m1)
	if err := sink.errs[info.Username]; err != nil {
		t.Fatalf("%s: the delivery was refused: %v", d.name, err)
	}
	f.n++
	// Into the folder filled, not one the delivery made for itself.
	check := s.opts.Index.OpenUser(info)
	defer check.Close() //nolint:errcheck
	fo, err := check.OpenFolder("INBOX", 0)
	if err != nil {
		t.Fatal(err)
	}
	if fo.Messages != uint32(f.n) {
		t.Fatalf("%s: the folder holds %d messages after the delivery, want %d", d.name, fo.Messages, f.n)
	}
	return m1.TotalAlloc - m0.TotalAlloc
}

func TestADeliveryCostsNothingAFolderMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("fills two folders a driver")
	}
	// Under the race detector every allocation is the detector's too, and
	// the 36,000 deliveries took 266 of the package's 276 s, past the gate's
	// 10 min on a slower runner. The plain run of the gate measures it.
	if raceDetector {
		t.Skip("allocations under the race detector measure the detector; the plain run measures a delivery")
	}
	// Two folders a driver, each in its own directory, filled at once; the
	// deliveries measured go one at a time, as TotalAlloc counts the whole
	// process, and each into a folder no measure has touched yet.
	smallF := make([]*costFolder, len(costDrivers))
	largeF := make([]*costFolder, len(costDrivers))
	var all []*costFolder
	sizes := map[*costFolder]int{}
	for i, d := range costDrivers {
		smallF[i], largeF[i] = newCostFolder(t, d), newCostFolder(t, d)
		sizes[smallF[i]], sizes[largeF[i]] = costSmall, costLarge
		all = append(all, smallF[i], largeF[i])
	}
	fillAll(t, all, sizes)
	small := make([]uint64, len(costDrivers))
	large := make([]uint64, len(costDrivers))
	for i := range costDrivers {
		small[i] = smallF[i].measure(t)
		large[i] = largeF[i].measure(t)
	}
	for i, d := range costDrivers {
		small, large := small[i], large[i]
		t.Run(d.name, func(t *testing.T) {
			grow := (float64(large) - float64(small)) / (costLarge - costSmall)
			measured := fmt.Sprintf("one delivery allocates %d B into %d, %d B into %d: %.1f B a message, bound %d",
				small, costSmall, large, costLarge, grow, costNoise)
			why, marked := costExpectedFail[d.name]
			switch ok := grow <= costNoise; {
			case marked && ok:
				t.Errorf("%s now passes (%s): drop its expected-fail mark", d.name, measured)
			case marked:
				t.Logf("%s, expected to fail until %s: %s", d.name, why, measured)
			case !ok:
				t.Errorf("%s: %s", d.name, measured)
			default:
				t.Logf("%s: %s", d.name, measured)
			}
		})
	}
}
