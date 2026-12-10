package mailops

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/foldercounts"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

// cacheTTL bounds how long a display value is served before a recount.
const cacheTTL = time.Second

// overStatusMaxDelay bounds how long after login the userdb over-flag is
// trusted (the reference's 10s guard).
const overStatusMaxDelay = 10 * time.Second

// Refusal names why a save was refused; protocols word it their own way.
type Refusal int

const (
	RefusedMailSize Refusal = iota + 1
	RefusedMessageCount
	RefusedOverQuota
)

// RefusedError is a save the quota refused.
type RefusedError struct {
	Reason    Refusal
	Size, Max int64
}

func (e *RefusedError) Error() string {
	switch e.Reason {
	case RefusedMailSize:
		return fmt.Sprintf("Requested allocation size %d exceeds max mail size %d", e.Size, e.Max)
	case RefusedMessageCount:
		return "Too many messages in the mailbox"
	}
	return "Quota exceeded"
}

// Quota is one session's quota state: the short usage cache, the warning
// baseline and the once-per-session over-status check.
type Quota struct {
	cfg      QuotaConfig
	box      mailbox.Box
	user     *mailbox.UserInfo
	delivery bool

	cacheUsage quota.Usage
	cacheAt    time.Time
	snap       quota.Usage
	snapSet    bool

	overStatusChecked bool
	loginAt           time.Time
	// uncounted are the folders the last delivery count took from their
	// index, whole: their rows are written with the delivery's (#2812).
	uncounted map[string]bool
	// behind are this session's folders changed since their rows were last
	// written: a count before the command's flush reads them from the index.
	behind map[string]bool
	// rowTried are the folders whose rows this session has had written once:
	// one whose row cannot be written (sizeless) is not tried at every command.
	rowTried map[string]bool
	// pending is what this delivery has already checked and not yet written:
	// a later target of the same message is checked with it counted.
	pending quota.Usage
	// planned is the delivery's usage before its first planned save and the
	// limits it was checked against, for the warnings once the saves are written.
	planned    quota.Usage
	plannedLim quota.Limits
	plannedSet bool
	// counted is the delivery's usage, counted once: by the check before the
	// filter, and used again by the check of each save.
	counted *quota.Usage
}

// PrecheckDelivery checks a delivery to folder before its filter runs, so a
// filter does not act on a message the quota refuses. It counts the usage the
// saves are then checked with, and fires no warning.
func (q *Quota) PrecheckDelivery(folder string, bytes int64) error {
	if !q.delivery {
		return q.CheckSave(folder, bytes)
	}
	_, _, err := q.checkPlan(folder, bytes)
	return err
}

// CheckPlanned is CheckSave for one save of a delivery that may save the same
// message to several folders: the saves already planned are counted, and the
// warnings wait for CommitPlanned.
func (q *Quota) CheckPlanned(folder string, bytes int64) error {
	if !q.delivery {
		return q.CheckSave(folder, bytes)
	}
	u, lim, err := q.checkPlan(folder, bytes)
	if err != nil || u == nil {
		return err
	}
	if !q.plannedSet {
		q.planned, q.plannedLim, q.plannedSet = *u, lim, true
	}
	q.pending.StorageBytes += bytes
	q.pending.Messages++
	return nil
}

// checkPlan is one delivery check against folder, with the planned saves
// counted; it returns the usage before them, or nil when no limit applies.
func (q *Quota) checkPlan(folder string, bytes int64) (*quota.Usage, quota.Limits, error) {
	if !q.cfg.Engine || q.user == nil {
		return nil, quota.Limits{}, nil
	}
	if ms := q.cfg.MailSize; ms > 0 && bytes > ms {
		return nil, quota.Limits{}, &RefusedError{Reason: RefusedMailSize, Size: bytes, Max: ms}
	}
	if mmc := q.cfg.Policy.MailboxMessageCount; mmc > 0 {
		if cur, ok := q.folderMessageCount(folder); ok && cur+1 > mmc {
			return nil, quota.Limits{}, &RefusedError{Reason: RefusedMessageCount}
		}
	}
	return q.deliveryUsage(folder, bytes)
}

// CommitPlanned runs the warnings and the mirror once for the planned saves,
// now written, and forgets them.
func (q *Quota) CommitPlanned() {
	if q.plannedSet {
		after := quota.Usage{StorageBytes: q.planned.StorageBytes + q.pending.StorageBytes,
			Messages: q.planned.Messages + q.pending.Messages}
		q.fireDelivery(q.plannedLim, q.planned, after)
	}
	q.ClearPending()
}

// ClearPending forgets the planned saves: given up.
func (q *Quota) ClearPending() {
	q.pending, q.planned, q.plannedLim, q.plannedSet = quota.Usage{}, quota.Usage{}, quota.Limits{}, false
}

func newQuota(cfg QuotaConfig, box mailbox.Box, user *mailbox.UserInfo, delivery bool) *Quota {
	return &Quota{cfg: cfg, box: box, user: user, delivery: delivery, loginAt: time.Now()}
}

// Limits are the user's quota rules.
func (q *Quota) Limits() quota.Limits {
	if q.user == nil {
		return quota.Limits{}
	}
	return quota.ParseRules(q.user.QuotaRules)
}

// Changed drops the display cache after a change whose size is not known.
func (q *Quota) Changed() { q.cacheAt = time.Time{} }

// Usage sums the account's usage, naming the caller: counting locks every
// folder, so a total without one answers nothing (#1634).
func (q *Quota) Usage(reason string, useCache bool) (quota.Usage, error) {
	if q.box == nil {
		return quota.Usage{}, nil
	}
	if useCache && !q.cacheAt.IsZero() && time.Since(q.cacheAt) < cacheTTL {
		quota.MetricUsageCount.WithLabelValues("hit", reason).Inc()
		return q.cacheUsage, nil
	}
	quota.MetricUsageCount.WithLabelValues("miss", reason).Inc()
	entries, err := q.box.ListFolders()
	if err != nil {
		return quota.Usage{}, err
	}
	u, missing := quota.CountUsageMissing(q.box, mailbox.SelectableNames(entries), q.Limits(), q.rows())
	// The folders counted from their index get their rows at the command's end,
	// once a session: an account written only over IMAP or JMAP has rows for
	// every folder it counts, not only those it writes to (#2814).
	for _, f := range missing {
		if !q.rowTried[f] {
			addMark(&q.rowTried, f)
			addMark(&q.uncounted, f)
		}
	}
	q.cacheUsage, q.cacheAt = u, time.Now()
	if os := q.cfg.Policy.OverStatus; os.Mask != "" && os.LazyCheck && !q.overStatusChecked {
		q.evalOverStatus(u)
	}
	return u, nil
}

// LoginOverStatus runs the quota_over_status check at login unless it is lazy.
func (q *Quota) LoginOverStatus() {
	if os := q.cfg.Policy.OverStatus; os.Mask != "" && !os.LazyCheck {
		if u, err := q.Usage("login-over-status", false); err == nil {
			q.evalOverStatus(u)
		}
	}
}

func (q *Quota) evalOverStatus(u quota.Usage) {
	os := q.cfg.Policy.OverStatus
	if os.Mask == "" || q.overStatusChecked || q.user == nil {
		return
	}
	if time.Since(q.loginAt) > overStatusMaxDelay {
		return
	}
	q.overStatusChecked = true
	flagged := q.user.QuotaOverFlag != "" && quota.WildcardMatchIcase(q.user.QuotaOverFlag, os.Mask)
	actual := quota.IsOverAny(u, q.cfg.Policy.Scale(q.Limits()))
	if actual != flagged {
		q.cfg.Warner.FireOverStatus(q.user.Username, q.user.Home, os.Execute, q.user.QuotaOverFlag, actual)
	}
}

// CheckSave refuses a save of bytes into folder that the quota does not allow;
// it runs before a UID is allocated. A failed usage read lets the save through.
func (q *Quota) CheckSave(folder string, bytes int64) error {
	return q.CheckBatch(folder, bytes, 1, bytes)
}

// CheckBatch is CheckSave for count messages of bytes in all, counted once;
// largest is the biggest of them, which max_mail_size is checked against.
func (q *Quota) CheckBatch(folder string, bytes, count, largest int64) error {
	if !q.cfg.Engine || q.user == nil || count == 0 {
		return nil
	}
	if ms := q.cfg.MailSize; ms > 0 && largest > ms {
		return &RefusedError{Reason: RefusedMailSize, Size: largest, Max: ms}
	}
	if mmc := q.cfg.Policy.MailboxMessageCount; mmc > 0 {
		if cur, ok := q.folderMessageCount(folder); ok && cur+count > mmc {
			return &RefusedError{Reason: RefusedMessageCount}
		}
	}
	if q.delivery {
		return q.checkDelivery(folder, bytes)
	}
	lim, ignore := q.Limits().EffectiveLimits(folder)
	if ignore {
		return nil
	}
	effLim := q.cfg.Policy.Scale(lim)
	if effLim.Unlimited() {
		return nil
	}
	u, err := q.Usage("enforce", false)
	if err != nil {
		return nil
	}
	q.snap, q.snapSet = u, true
	if quota.IsOver(u, effLim, bytes, count) {
		return &RefusedError{Reason: RefusedOverQuota}
	}
	return nil
}

// CheckUpload refuses bytes of uploads the storage limit has no room for; an
// upload is not a message yet, so the message limit does not apply.
func (q *Quota) CheckUpload(bytes int64) error {
	if !q.cfg.Engine || q.user == nil {
		return nil
	}
	lim := q.cfg.Policy.Scale(q.Limits())
	if lim.Unlimited() {
		return nil
	}
	u, err := q.Usage("enforce", false)
	if err != nil {
		return nil
	}
	if quota.IsOver(u, lim, bytes, 0) {
		return &RefusedError{Reason: RefusedOverQuota}
	}
	return nil
}

// checkDelivery is the delivery limit: storage grace applies, and the
// warnings and the mirror take the accepted size here.
func (q *Quota) checkDelivery(folder string, bytes int64) error {
	u, lim, err := q.deliveryUsage(folder, bytes)
	if err != nil || u == nil {
		return err
	}
	q.fireDelivery(lim, *u, quota.Usage{StorageBytes: u.StorageBytes + bytes, Messages: u.Messages + 1})
	return nil
}

// deliveryUsage checks one delivery save against folder's limits, with the
// saves already planned counted; it returns the usage before them and the
// account's limits, or nil when no limit applies.
func (q *Quota) deliveryUsage(folder string, bytes int64) (*quota.Usage, quota.Limits, error) {
	if len(q.user.QuotaRules) == 0 {
		return nil, quota.Limits{}, nil
	}
	lim := q.Limits()
	effLim, ignore := lim.EffectiveLimits(folder)
	effLim = q.cfg.Policy.Scale(effLim)
	if ignore || effLim.Unlimited() {
		return nil, quota.Limits{}, nil
	}
	if q.counted == nil {
		u := q.countFilled(mailbox.SelectableNames(q.deliveryFolders()), lim)
		q.counted = &u
	}
	u := *q.counted
	with := quota.Usage{StorageBytes: u.StorageBytes + q.pending.StorageBytes, Messages: u.Messages + q.pending.Messages}
	if quota.IsOverWithGrace(with, effLim, bytes, 1, q.cfg.Policy.StorageGrace) {
		return nil, quota.Limits{}, &RefusedError{Reason: RefusedOverQuota}
	}
	return &u, lim, nil
}

// fireDelivery runs the warnings and the mirror for a delivery that took the
// usage from before to after.
func (q *Quota) fireDelivery(lim quota.Limits, before, after quota.Usage) {
	if len(q.cfg.Policy.Warnings) > 0 {
		q.cfg.Warner.Fire(q.user.Username, q.user.Home, q.cfg.Policy.Warnings, q.cfg.Policy.Scale(lim), before, after)
	}
	if q.cfg.Clone != nil {
		q.cfg.Clone.Mirror(q.user.Username, after)
	}
}

// rows is the account's summary less the folders this session changed and
// has not written yet.
func (q *Quota) rows() map[string]foldercounts.Row {
	rows := quota.SummaryRows(q.box)
	for f := range q.behind {
		delete(rows, f)
	}
	return rows
}

// deliveryFolders is the folder list for the delivery's count: the kept one
// where the store keeps it (#2773); every other caller walks.
func (q *Quota) deliveryFolders() []mailbox.FolderEntry {
	if kl, ok := q.box.(interface {
		KeptFolders() ([]mailbox.FolderEntry, error)
	}); ok {
		entries, _ := kl.KeptFolders()
		return entries
	}
	entries, _ := q.box.ListFolders()
	return entries
}

// countFilled is the usage with every folder's sizeless records filled first,
// so a folder no session has opened still sums its records (#1728): one read
// of a folder's index answers both, and a fill rereads only the folder it
// stamped (#2722).
func (q *Quota) countFilled(folders []string, lim quota.Limits) quota.Usage {
	counter, ok := mailbox.Counting(q.box).(mailbox.FolderCounter)
	filler, canFill := q.box.(interface {
		FillSizelessUIDs(*mailbox.Folder, []uint32) (int, error)
		FillSizeless(*mailbox.Folder) (int, error)
	})
	if !ok || !canFill {
		q.fillSizes(folders)
		return quota.CountUsage(q.box, folders, lim)
	}
	var u quota.Usage
	// A folder with a row in the account's summary is taken from it; the
	// others are counted from their index as before (#2812).
	rows := q.rows()
	fromRows := 0
	defer func() { foldercounts.Counted(fromRows, len(folders)-fromRows) }()
	for _, name := range folders {
		_, ignore := lim.EffectiveLimits(name)
		if r, ok := rows[name]; ok {
			fromRows++
			if !ignore {
				u.StorageBytes += int64(r.VSize)
				u.Messages += int64(r.Messages)
			}
			continue
		}
		if !ignore {
			quota.MetricFoldersOpened.Inc()
		}
		fc, err := counter.CountFolder(name)
		if err != nil {
			continue
		}
		if !fc.SizelessListed || len(fc.Sizeless) > 0 {
			var n int
			var ferr error
			if fc.SizelessListed {
				n, ferr = filler.FillSizelessUIDs(fc.Folder, fc.Sizeless)
			} else {
				n, ferr = filler.FillSizeless(fc.Folder)
			}
			if ferr != nil {
				slog.Warn("mailops: sizes not filled", "folder", name, "err", ferr)
			}
			if n > 0 {
				if fc, err = counter.CountFolder(name); err != nil {
					continue
				}
			}
		}
		// The row is written with the delivery's, if the folder is whole then.
		addMark(&q.uncounted, name)
		if ignore {
			continue
		}
		u.StorageBytes += int64(fc.VSize)
		u.Messages += int64(fc.Messages)
	}
	return u
}

func (q *Quota) fillSizes(folders []string) {
	for _, name := range folders {
		f, err := q.box.Folder(name, 0)
		if err != nil {
			continue
		}
		if _, ferr := q.box.FillSizeless(f); ferr != nil {
			slog.Warn("mailops: sizes not filled", "folder", name, "err", ferr)
		}
	}
}

func (q *Quota) folderMessageCount(folder string) (int64, bool) {
	box := q.box
	if !q.delivery {
		box = mailbox.Counting(box)
	}
	f, err := box.Folder(folder, 0)
	if err != nil {
		return 0, false
	}
	md, err := q.box.Metadata(f.ID)
	if err != nil {
		return 0, false
	}
	return int64(md.Messages), true
}

// CaptureSnap takes the current usage as the "before" side of a warning
// crossing; cached is enough, it is not a decision (#1634).
func (q *Quota) CaptureSnap() {
	if len(q.cfg.Policy.Warnings) == 0 {
		return
	}
	if u, err := q.Usage("warning-baseline", true); err == nil {
		q.snap, q.snapSet = u, true
	}
}

// SeedSnap captures a baseline only when none exists yet.
func (q *Quota) SeedSnap() {
	if !q.snapSet {
		q.CaptureSnap()
	}
}

// committed moves the usage by one committed change and fires the warnings
// and the mirror; a delivery did both at the check.
func (q *Quota) committed(sized bool, dBytes, dMessages int64) {
	if q.delivery {
		return
	}
	after, have := quota.Usage{}, false
	if sized {
		after, have = q.afterDelta(dBytes, dMessages)
	}
	if !have {
		q.Changed()
	}
	wantWarn := len(q.cfg.Policy.Warnings) > 0 && q.snapSet
	wantClone := q.cfg.Clone != nil
	if !wantWarn && !wantClone {
		return
	}
	if !have {
		var err error
		if after, err = q.Usage("post-write", true); err != nil {
			return
		}
	}
	if wantWarn {
		q.fireWarnings(after)
	}
	if wantClone && q.user != nil {
		q.cfg.Clone.Mirror(q.user.Username, after)
	}
}

// afterDelta builds on a fresh cached total instead of a sweep (#1548); the
// timestamp stays, so another session's change still arrives within the TTL.
func (q *Quota) afterDelta(dBytes, dMessages int64) (quota.Usage, bool) {
	if q.cacheAt.IsZero() || time.Since(q.cacheAt) >= cacheTTL {
		return quota.Usage{}, false
	}
	u := q.cacheUsage
	u.StorageBytes = max(u.StorageBytes+dBytes, 0)
	u.Messages = max(u.Messages+dMessages, 0)
	q.cacheUsage = u
	return u, true
}

func (q *Quota) fireWarnings(after quota.Usage) {
	if len(q.cfg.Policy.Warnings) == 0 || !q.snapSet || q.user == nil {
		return
	}
	before := q.snap
	q.snap = after
	q.cfg.Warner.Fire(q.user.Username, q.user.Home, q.cfg.Policy.Warnings, q.cfg.Policy.Scale(q.Limits()), before, after)
}
