// Package autoexpunge runs a namespace's expunge rules for one user: a folder
// loses its oldest messages past its message count, then those older than its
// age, as the reference does after a session or a delivery.
package autoexpunge

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Rule is one configured folder's: Name is a folder or, with * or ?, a mask.
type Rule struct {
	Name     string
	Age      time.Duration
	MaxMails uint32
}

// Rules are the entries of a mailboxes block that carry a rule, by name.
func Rules(m map[string]mailbox.AutoMailbox) []Rule {
	var out []Rule
	for name, mb := range m {
		if mb.HasAutoexpunge() {
			out = append(out, Rule{Name: name, Age: mb.Autoexpunge, MaxMails: mb.AutoexpungeMaxMails})
		}
	}
	slices.SortFunc(out, func(a, b Rule) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// What a run is started by, for the counter and the log line.
const (
	TriggerIMAP    = "imap"
	TriggerPOP3    = "pop3"
	TriggerLMTP    = "lmtp"
	TriggerCommand = "command"
)

// Which rule removed a message.
const (
	ruleAge   = "age"
	ruleCount = "count"
)

var metricExpunged = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "yarilo_autoexpunge_messages_total",
	Help: "Messages removed by a folder's expunge rule, by what started the run and by the rule: count for a folder above its message count, age for a message older than the folder's age.",
}, []string{"trigger", "rule"})

// MetricForTest is the counter for trigger and rule. Test seam.
func MetricForTest(trigger, rule string) prometheus.Counter {
	return metricExpunged.WithLabelValues(trigger, rule)
}

// Runner runs the rules over one user's box.
type Runner struct {
	// Box is the namespace's box; its counting view answers the check.
	Box mailbox.Box
	// Ops is the expunge path, which tells quota, search, threads and the
	// sessions with the folder open.
	Ops   *mailops.Ops
	Rules []Rule
	// Batch is how many messages one commit removes.
	Batch int
	// StampSkew is how far ahead of the clock a folder's rename time may lie
	// and still be trusted; one further ahead counts as none.
	StampSkew time.Duration
	// Locker, when set, keeps two processes off one user: the lock is tried
	// once, only when a folder has work, and never waited for.
	Locker    locks.Locker
	LockOwner string
	LockTTL   time.Duration
	Trigger   string
}

// Folder is one folder's outcome.
type Folder struct {
	Name    string
	ByCount int
	ByAge   int
	Err     error
}

// Expunged is what the folder lost.
func (f Folder) Expunged() int { return f.ByCount + f.ByAge }

// Result is a run's outcome: Busy says another process held the user and the
// run left the work to it.
type Result struct {
	Folders []Folder
	Busy    bool
}

// Expunged is what the run removed over every folder.
func (r Result) Expunged() int {
	n := 0
	for _, f := range r.Folders {
		n += f.Expunged()
	}
	return n
}

// now is the run's clock. Test seam.
var now = time.Now

// stopping is set once the process is shutting down: a run is not started
// then, as the reference starts none, and one under way stops at its next
// batch. procCtx is the process's context for the runs.
var (
	stopping atomic.Bool
	procCtx  atomic.Pointer[context.Context]
)

// StopOn ties the runs to ctx, the process's: none starts once it is done.
func StopOn(ctx context.Context) {
	procCtx.Store(&ctx)
	context.AfterFunc(ctx, func() { stopping.Store(true) })
}

// Resume undoes StopOn, for a test that stopped the runs.
func Resume() {
	stopping.Store(false)
	procCtx.Store(nil)
}

// Stopping says the process is shutting down.
func Stopping() bool { return stopping.Load() }

// Context is the process's context for a run, Background before StopOn.
func Context() context.Context {
	if c := procCtx.Load(); c != nil {
		return *c
	}
	return context.Background()
}

// Run checks each rule's folders and expunges those with work. A folder that
// fails is reported and the run goes on to the next one.
func (r *Runner) Run(ctx context.Context) Result {
	var res Result
	if len(r.Rules) == 0 || Stopping() {
		return res
	}
	user := r.Box.Username()
	t := now()
	var held *locks.Held
	locked := r.Locker == nil
	defer func() {
		if held != nil {
			if err := held.Release(); err != nil {
				slog.Debug("autoexpunge: lock release", "user", user, "err", err)
			}
		}
	}()
	counting := mailbox.Counting(r.Box)
	var listed []string
	listedOnce := false
	for _, rule := range r.Rules {
		var names []string
		if mailbox.IsAutoexpungeMask(rule.Name) {
			if !listedOnce {
				listedOnce = true
				entries, err := counting.ListFolders()
				if err != nil {
					res.Folders = append(res.Folders, Folder{Name: rule.Name, Err: err})
					slog.Warn("autoexpunge: folders not listed", "user", user, "mask", rule.Name, "err", err)
					continue
				}
				listed = mailbox.SelectableNames(entries)
			}
			names = matching(listed, rule.Name)
		} else {
			names = []string{rule.Name}
		}
		for _, name := range names {
			if ctx.Err() != nil {
				return res
			}
			work, err := needsWork(counting, name, rule, t)
			if err == nil && !work {
				continue
			}
			if err != nil {
				res.Folders = append(res.Folders, r.failed(user, name, err))
				continue
			}
			if !locked {
				h, err := locks.TryTake(locks.WithSite(ctx, "autoexpunge"), r.Locker, locks.AutoexpungeKey(user), r.LockOwner, r.LockTTL)
				switch {
				case errors.Is(err, locks.ErrBusy):
					res.Busy = true
					return res
				case err != nil:
					// As the reference without its lock file: the work is
					// done anyway, the lock only spares a second process.
					slog.Warn("autoexpunge: user lock not taken, the rules run without it", "user", user, "err", err)
				default:
					held = h
				}
				locked = true
			}
			f := r.expunge(ctx, name, rule, t)
			if f.Err != nil && !mailboxbase.FolderGone(mailboxbase.FolderGoneAutoexpunge, user, name, f.Err) {
				slog.Warn("autoexpunge: folder not expunged", "user", user, "folder", name,
					"trigger", r.Trigger, "expunged", f.Expunged(), "err", f.Err)
			}
			if f.Err != nil || f.Expunged() > 0 {
				res.Folders = append(res.Folders, f)
			}
		}
	}
	r.report(user, res)
	return res
}

func (r *Runner) failed(user, name string, err error) Folder {
	err = mailboxbase.GoneIfDeleted(r.Box, name, err)
	if !mailboxbase.FolderGone(mailboxbase.FolderGoneAutoexpungeCheck, user, name, err) {
		slog.Warn("autoexpunge: folder not checked", "user", user, "folder", name, "trigger", r.Trigger, "err", err)
	}
	return Folder{Name: name, Err: err}
}

// report counts what went and says so in one line per run that removed any.
func (r *Runner) report(user string, res Result) {
	var parts []string
	for _, f := range res.Folders {
		metricExpunged.WithLabelValues(r.Trigger, ruleCount).Add(float64(f.ByCount))
		metricExpunged.WithLabelValues(r.Trigger, ruleAge).Add(float64(f.ByAge))
		if n := f.Expunged(); n > 0 {
			parts = append(parts, f.Name+"="+strconv.Itoa(n))
		}
	}
	if len(parts) > 0 {
		slog.Info("autoexpunge: messages expunged by the folder rules", "user", user, "trigger", r.Trigger,
			"messages", res.Expunged(), "folders", strings.Join(parts, " "))
	}
}

// matching is every listed folder the mask names: * any run of characters,
// the hierarchy separator included, ? one character.
func matching(names []string, mask string) []string {
	var out []string
	for _, n := range names {
		if globMatch(mask, n) {
			out = append(out, n)
		}
	}
	return out
}

// globMatch reports name matched by mask, where * is any run of characters
// and ? any one; every other character stands for itself.
func globMatch(mask, name string) bool {
	m, n := []rune(mask), []rune(name)
	mi, ni, star, mark := 0, 0, -1, 0
	for ni < len(n) {
		switch {
		case mi < len(m) && (m[mi] == '?' || m[mi] == n[ni]):
			mi++
			ni++
		case mi < len(m) && m[mi] == '*':
			star, mark = mi, ni
			mi++
		case star >= 0:
			mark++
			mi, ni = star+1, mark
		default:
			return false
		}
	}
	for mi < len(m) && m[mi] == '*' {
		mi++
	}
	return mi == len(m)
}

// expireBefore is the save time a message must be at or before to go.
func expireBefore(t time.Time, age time.Duration) int64 {
	if age <= 0 {
		return 0
	}
	return t.Add(-age).Unix()
}

// needsWork is the check before the lock, from the folder's count and its
// oldest message: a folder at or below its count with nothing old enough is
// not touched. A folder that is not there has nothing to do.
func needsWork(box mailbox.Box, name string, rule Rule, t time.Time) (bool, error) {
	ok, err := box.FolderExists(name)
	if err != nil || !ok {
		return false, err
	}
	f, err := box.Folder(name, 0)
	if err != nil {
		return false, err
	}
	if rule.Age == 0 {
		return f.Messages > rule.MaxMails, nil
	}
	if rule.MaxMails > 0 && f.Messages > rule.MaxMails {
		return true, nil
	}
	first, err := oldest(box, f.ID, 1)
	if err != nil || len(first) == 0 {
		return false, err
	}
	saved, err := mailboxbase.SavedAt(box, name, first[0])
	if gone(err) {
		// Expunged since the read: the run under the lock reads again.
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return saved.Unix() <= expireBefore(t, rule.Age), nil
}

// expunge removes the folder's due messages, oldest first, a batch per commit.
func (r *Runner) expunge(ctx context.Context, name string, rule Rule, t time.Time) Folder {
	out := Folder{Name: name}
	expire := expireBefore(t, rule.Age)
	batch := max(r.Batch, 1)
	for ctx.Err() == nil {
		f, err := r.Box.Folder(name, 0)
		if err != nil {
			out.Err = err
			return out
		}
		stamp := int64(0)
		if rs, ok := r.Box.(mailbox.RenameStamped); ok {
			if at, ok := rs.RenameStamp(f.ID); ok && int64(at) <= t.Add(r.StampSkew).Unix() {
				// A stamp further ahead is not trusted, as the reference.
				stamp = int64(at)
			}
		}
		msgs, err := oldest(r.Box, f.ID, batch)
		if err != nil {
			out.Err = err
			return out
		}
		batchRead(name, msgs)
		doomed, byRule, done, err := r.due(name, msgs, f.Messages, rule, expire, stamp)
		if err != nil {
			out.Err = err
			return out
		}
		if len(doomed) > 0 {
			removed, _, err := r.Ops.ExpungeMarked(r.Box, f, name, doomed)
			for _, m := range removed {
				if byRule[m.UID] == ruleCount {
					out.ByCount++
				} else {
					out.ByAge++
				}
			}
			if err != nil {
				out.Err = err
				return out
			}
			if len(removed) == 0 {
				return out
			}
		}
		if done || len(doomed) == 0 {
			return out
		}
	}
	return out
}

// due picks the batch's messages a rule removes, in the reference's order:
// above the count every message goes, whatever its age; below it a message
// goes while it and the folder's last rename are both at or before expire,
// and the first one younger ends the folder. A message expunged meanwhile is
// passed over.
func (r *Runner) due(name string, msgs []*mailbox.MessageMeta, count uint32, rule Rule, expire, stamp int64) (
	doomed []*mailbox.MessageMeta, byRule map[uint32]string, done bool, err error) {
	byRule = make(map[uint32]string, len(msgs))
	for i, m := range msgs {
		left := int64(count) - int64(i)
		if rule.MaxMails > 0 && left > int64(rule.MaxMails) {
			doomed = append(doomed, m)
			byRule[m.UID] = ruleCount
			continue
		}
		if rule.Age == 0 {
			return doomed, byRule, true, nil
		}
		saved, serr := mailboxbase.SavedAt(r.Box, name, m)
		if gone(serr) {
			continue
		}
		if serr != nil {
			return nil, nil, false, serr
		}
		if max(stamp, saved.Unix()) > expire {
			return doomed, byRule, true, nil
		}
		doomed = append(doomed, m)
		byRule[m.UID] = ruleAge
	}
	return doomed, byRule, false, nil
}

// batchRead runs once a batch is read, before it is judged. Test seam.
var batchRead = func(string, []*mailbox.MessageMeta) {}

// gone is a message expunged by someone else since its record was read.
func gone(err error) bool {
	return errors.Is(err, mailbox.ErrExpunged) || errors.Is(err, os.ErrNotExist)
}

// oldest reads the folder's first n records, the oldest saves.
func oldest(box mailbox.Box, folderID uint64, n int) ([]*mailbox.MessageMeta, error) {
	if o, ok := box.(mailbox.OldestReader); ok {
		return o.OldestMessages(folderID, n)
	}
	msgs, err := box.Messages(folderID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil || len(msgs) <= n {
		return msgs, err
	}
	return msgs[:n], nil
}
