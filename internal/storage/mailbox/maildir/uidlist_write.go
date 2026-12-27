package maildir

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/filelock"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// uidRecord is one list entry. Sizes are carried only when the name does not
// already spell them, which is the rule the reference writes by.
type uidRecord struct {
	uid      uint32
	base     string
	guid     [16]byte
	hasGUID  bool
	psize    uint32
	vsize    uint32
	hasSizes bool
}

// uidList is a folder's list: the header the index adopts, and the records in
// the order they were written.
type uidList struct {
	uidValidity uint32
	nextUID     uint32
	guid        string
	records     []uidRecord
	torn        bool // a line no rule explains: what follows it is unrecoverable
	// unordered names the first row whose uid is not above the one before.
	unordered string
}

// readUIDListFile parses the whole file. A line that parses adds a record; the
// first that does not ends the list and marks it torn. The next uid comes from
// the rows too: an appended row leaves the header behind it (#1840).
func readUIDListFile(path string) (*uidList, error) {
	listParses.Add(1)
	f, err := openPath(path)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck
	l := &uidList{}
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			if strings.HasPrefix(line, "3 ") {
				parseUIDListHeader(line, l)
				continue
			}
			l.torn = true
			break
		}
		rec, ok := parseUIDListRecord(line)
		if !ok {
			l.torn = true
			break
		}
		if n := len(l.records); n > 0 && rec.uid <= l.records[n-1].uid && l.unordered == "" {
			l.unordered = line
		}
		l.records = append(l.records, rec)
	}
	if err := sc.Err(); err != nil {
		// A line past the scanner's limit is torn in the same sense: what
		// follows it cannot be reached.
		l.torn = true
	}
	for _, rec := range l.records {
		if rec.uid >= l.nextUID {
			l.nextUID = rec.uid + 1
		}
	}
	return l, nil
}

func parseUIDListHeader(line string, l *uidList) {
	for _, fld := range strings.Fields(line)[1:] {
		if len(fld) < 2 {
			continue
		}
		switch fld[0] {
		case 'V':
			if n, err := strconv.ParseUint(fld[1:], 10, 32); err == nil {
				l.uidValidity = uint32(n)
			}
		case 'N':
			if n, err := strconv.ParseUint(fld[1:], 10, 32); err == nil {
				l.nextUID = uint32(n)
			}
		case 'G':
			l.guid = fld[1:]
		}
	}
}

func parseUIDListRecord(line string) (uidRecord, bool) {
	sep := strings.Index(line, " :")
	if sep < 0 {
		return uidRecord{}, false
	}
	rec := uidRecord{base: line[sep+2:]}
	fields := strings.Fields(line[:sep])
	if len(fields) == 0 {
		return uidRecord{}, false
	}
	uid, err := strconv.ParseUint(fields[0], 10, 32)
	if err != nil || uid == 0 || uid > mailbox.MaxUID {
		// The reference reads a uid of 2^32-1 or above as a corrupt list.
		return uidRecord{}, false
	}
	rec.uid = uint32(uid)
	for _, fld := range fields[1:] {
		if len(fld) < 2 {
			continue
		}
		switch fld[0] {
		case 'G':
			raw, derr := hex.DecodeString(fld[1:])
			if derr != nil || len(raw) != 16 {
				continue
			}
			copy(rec.guid[:], raw)
			rec.hasGUID = true
		case 'S':
			if n, perr := strconv.ParseUint(fld[1:], 10, 32); perr == nil {
				rec.psize, rec.hasSizes = uint32(n), true
			}
		case 'W':
			if n, perr := strconv.ParseUint(fld[1:], 10, 32); perr == nil {
				rec.vsize, rec.hasSizes = uint32(n), true
			}
		}
	}
	return rec, true
}

// String renders one record: keys before the separator, base name after it.
func (r uidRecord) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d", r.uid)
	if r.hasGUID {
		fmt.Fprintf(&b, " G%s", hex.EncodeToString(r.guid[:]))
	}
	if r.hasSizes {
		fmt.Fprintf(&b, " S%d W%d", r.psize, r.vsize)
	}
	fmt.Fprintf(&b, " :%s", r.base)
	return b.String()
}

// nameCarriesSizes reports whether the base already spells both numbers, in
// which case a record repeating them is the reference's "omit the keys" case.
func nameCarriesSizes(base string) bool {
	return strings.Contains(base, ",S=") && strings.Contains(base, ",W=")
}

// measureSizes reads the file for the two numbers a name does not carry: the
// physical size, and the virtual one a lone LF grows under CRLF.
func measureSizes(l *mailcrypt.Layer, path string) (psize, vsize uint32, err error) {
	f, err := l.OpenFile(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close() //nolint:errcheck
	c := &sizeCounter{}
	if _, err := io.Copy(c, f); err != nil {
		return 0, 0, err
	}
	return c.phys, c.phys + c.lfNoCR, nil
}

// holdList takes the list's lock for site and returns its release, which
// records how long the site held it.
func (u *userMailbox) holdList(folder, site string) (func(), error) {
	forget := u.noteHold("list:"+folder, site)
	path := u.uidListPath(folder)
	unlock, err := u.dotlock(path)
	if err != nil {
		forget()
		if h, ok := listHolders.Load(path); ok {
			// Held in this process: name the site and how long, so the
			// refusal says where to look (reviewer, 2026-12-07).
			held, _ := h.(listHolder)
			return nil, fmt.Errorf("%w; held in this process by %s for %s", err, held.site, time.Since(held.since).Round(time.Millisecond))
		}
		return nil, err
	}
	heldFrom := time.Now()
	me := listHolder{site: site, since: heldFrom}
	listHolders.Store(path, me)
	metricLockAcquired.WithLabelValues(site).Inc()
	return func() {
		listHolders.CompareAndDelete(path, me)
		unlock()
		forget()
		metricLockHold.WithLabelValues(site).Observe(time.Since(heldFrom).Seconds())
	}, nil
}

// listHolders is who holds each list's lock in this process, by list path.
var listHolders sync.Map

type listHolder struct {
	site  string
	since time.Time
}

// appendUIDRowHeld writes one line at the end of the list, and reports false
// when the list cannot take a row blind (#1840). Caller holds the list.
func (u *userMailbox) appendUIDRowHeld(folder string, rec uidRecord) (bool, error) {
	path := u.uidListPath(folder)
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return false, nil // no list yet: the caller writes one whole
	}
	defer f.Close() //nolint:errcheck
	st, serr := f.Stat()
	if serr != nil || st.Size() == 0 {
		return false, nil
	}
	// A list ending mid-line is torn: the rewrite reports and mends it, and a
	// row after it would join the broken one.
	last := make([]byte, 1)
	if _, rerr := f.ReadAt(last, st.Size()-1); rerr != nil || last[0] != '\n' {
		return false, nil
	}
	// The header's next uid follows the row (#1701), patched in place while it
	// keeps its width; a wider number is the whole rewrite's to write.
	at, width, next, found := headerNextUID(f)
	// Below a row already there, appending would break the order: the rewrite
	// sorts instead. Two saves racing land here (#2086).
	if !found || rec.uid < next {
		return false, nil
	}
	patch := true
	digits := strconv.FormatUint(uint64(rec.uid)+1, 10)
	if patch && len(digits) != width {
		return false, nil
	}
	row := []byte(rec.String() + "\n")
	if _, werr := f.WriteAt(row, st.Size()); werr != nil {
		return false, fmt.Errorf("maildir/uidlist: append row: %w", werr)
	}
	defer func() {
		if after, aerr := f.Stat(); aerr == nil {
			u.appendedFrom(folder, stampOfFileInfo(st), stampOfFileInfo(after), len(row))
		}
	}()
	if patch {
		if _, werr := f.WriteAt([]byte(digits), at); werr != nil {
			return false, fmt.Errorf("maildir/uidlist: header next uid: %w", werr)
		}
	}
	if !u.b.fsync.SyncsList() {
		return true, nil
	}
	// Synced under the hold: the row is what tells the next reader this file
	// already has a uid, and a lost row hands the same name a second one.
	if serr := fsyncFile(f); serr != nil {
		return false, fmt.Errorf("maildir/uidlist: sync row: %w", serr)
	}
	return true, nil
}

// headerNextUID finds the header's next uid: where its digits start, how many
// there are, and the value.
func headerNextUID(f *os.File) (at int64, width int, next uint32, found bool) {
	buf := make([]byte, 256)
	n, _ := f.ReadAt(buf, 0)
	line := buf[:n]
	if i := bytes.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	i := bytes.Index(line, []byte(" N"))
	if i < 0 {
		return 0, 0, 0, false
	}
	start := i + 2
	end := start
	for end < len(line) && line[end] >= '0' && line[end] <= '9' {
		end++
	}
	v, err := strconv.ParseUint(string(line[start:end]), 10, 32)
	if err != nil {
		return 0, 0, 0, false
	}
	return int64(start), end - start, uint32(v), true
}

// withUIDListHeld reads, changes and rewrites the list. The caller holds it
// (holdList), for a whole reconcile or save section (#1840, #2184).
func (u *userMailbox) withUIDListHeld(folder string, fn func(l *uidList) error) error {
	path := u.uidListPath(folder)
	if err := u.ensureUIDListLocked(folder, 0); err != nil {
		return err
	}
	l, err := readUIDListFile(path)
	if err != nil {
		return fmt.Errorf("maildir/uidlist: read: %w", err)
	}
	if l.torn {
		u.reportTornUIDList(folder, path, l)
	}
	if err := fn(l); err != nil {
		return err
	}
	return u.writeUIDListLocked(folder, l)
}

// writeUIDListLocked rewrites the whole file: a temp, synced, then renamed.
// Caller holds the list; the header's next uid is recomputed.
func (u *userMailbox) writeUIDListLocked(folder string, l *uidList) error {
	path := u.uidListPath(folder)
	// Ascending, as every reader of the format requires (#2086).
	sort.SliceStable(l.records, func(i, j int) bool { return l.records[i].uid < l.records[j].uid })

	next := l.nextUID
	for _, rec := range l.records {
		if rec.uid >= next {
			next = rec.uid + 1
		}
	}
	if next == 0 {
		next = 1
	}
	l.nextUID = next
	if l.guid == "" {
		l.guid = randomGUID()
	}

	// Unique per writer: a shared name is one file two writers fill (#2179).
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("maildir/uidlist: create tmp: %w", err)
	}
	tmp := f.Name()
	bw := bufio.NewWriter(f)
	fmt.Fprintf(bw, "3 V%d N%d G%s\n", l.uidValidity, l.nextUID, l.guid) //nolint:errcheck
	for _, rec := range l.records {
		fmt.Fprintln(bw, rec.String()) //nolint:errcheck
	}
	if err := bw.Flush(); err != nil {
		f.Close()      //nolint:errcheck
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("maildir/uidlist: write: %w", err)
	}
	// Synced before the rename: a crash in between otherwise leaves a list of
	// zero length, and every file behind it takes a fresh uid.
	if u.b.fsync.SyncsList() {
		if err := fsyncFile(f); err != nil {
			f.Close()      //nolint:errcheck
			os.Remove(tmp) //nolint:errcheck
			return fmt.Errorf("maildir/uidlist: sync: %w", err)
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("maildir/uidlist: close: %w", err)
	}
	if beforeUIDListRename != nil {
		beforeUIDListRename(tmp)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("maildir/uidlist: rename: %w", err)
	}
	removeStaleListTemps(path)
	return nil
}

// removeStaleListTemps clears what a writer that died mid-write left: a unique
// name is never reused, so nothing else would. Young ones may be a writer's.
func removeStaleListTemps(path string) {
	left, _ := filepath.Glob(path + ".tmp*")
	for _, name := range left {
		if fi, err := statPath(name); err == nil && time.Since(fi.ModTime()) >= mailbox.StaleTemp {
			os.Remove(name) //nolint:errcheck
		}
	}
}

// syncFile is the durability call, and beforeUIDListRename runs after it. Test
// seams: the order is measured, not read off the comment above it.
var (
	syncFile            = (*os.File).Sync
	beforeUIDListRename func(tmp string)
)

// dotlock takes the lock beside the list and returns its release. Never the
// list itself: a rewrite renames over it, and the next writer would lock the
// new inode while the old holder still writes (#2179).
func (u *userMailbox) dotlock(path string) (func(), error) {
	h, err := filelock.Take(path+".lock", u.b.lockMethod, locktimes.Get().MaildirUIDListWait)
	if err != nil {
		return nil, fmt.Errorf("maildir/uidlist: %w", err)
	}
	return func() {
		if rerr := h.Release(); rerr != nil {
			slog.Warn("maildir: releasing the uidlist lock", "file", path, "err", rerr)
		}
	}, nil
}

// A writer's wait for the list is storage.maildir_uidlist_lock_wait: the hold
// is one append and an fsync, so a wait past it is a wedged mount, not a queue
// (#1840).

// listEntry is one uid the caller has just assigned to a name.
type listEntry struct {
	uid      uint32
	filename string
}

// recordUIDsHeld writes a batch of rows in one rewrite and returns the uids
// it refused: a base already listed under another uid keeps its owner (#1745).
func (u *userMailbox) recordUIDsHeld(folder string, entries []listEntry, seed uint32) ([]uint32, error) {
	var taken []uint32
	var uids []uint32
	var written *uidList
	beforeRows, beforeMod, beforeSize := 0, int64(0), int64(0)
	err := u.withUIDListHeld(folder, func(l *uidList) error {
		if seed != 0 && l.uidValidity == 0 {
			l.uidValidity = seed
		}
		beforeRows = len(l.records)
		if listDebug() {
			beforeMod, beforeSize = u.listStat(folder)
		}
		at := make(map[string]int, len(l.records))
		for i, rec := range l.records {
			at[rec.base] = i
		}
		for _, e := range entries {
			base := maildirBase(e.filename)
			if i, ok := at[base]; ok && l.records[i].uid != e.uid {
				taken = append(taken, e.uid)
				continue
			}
			rec := uidRecord{uid: e.uid, base: base}
			if !nameCarriesSizes(base) {
				psize, vsize, merr := measureSizes(u.cryptRead(folder), filepath.Join(u.folderPath(folder), "cur", e.filename))
				if merr == nil {
					rec.psize, rec.vsize, rec.hasSizes = psize, vsize, true
				}
			}
			if i, ok := at[base]; ok {
				l.records[i] = rec
				continue
			}
			at[base] = len(l.records)
			l.records = append(l.records, rec)
		}
		uids = make([]uint32, 0, len(entries))
		for _, e := range entries {
			uids = append(uids, e.uid)
		}
		written = l
		return nil
	})
	if err != nil {
		return nil, err
	}
	u.debugListWrite("reconcile-import", folder, uids, "", beforeRows, beforeMod, beforeSize)
	u.adoptWritten(folder, written)
	return taken, nil
}

// dropRowsHeld removes the rows of messages the reconcile expunged; the
// header's next uid stays, so a returning file takes a fresh uid (#2176).
func (u *userMailbox) dropRowsHeld(folder string, bases map[string]struct{}) error {
	var written *uidList
	beforeRows, beforeMod, beforeSize := 0, int64(0), int64(0)
	err := u.withUIDListHeld(folder, func(l *uidList) error {
		beforeRows = len(l.records)
		if listDebug() {
			beforeMod, beforeSize = u.listStat(folder)
		}
		kept := l.records[:0]
		for _, rec := range l.records {
			if _, gone := bases[rec.base]; !gone {
				kept = append(kept, rec)
			}
		}
		l.records = kept
		written = l
		return nil
	})
	if err != nil {
		return fmt.Errorf("maildir/sync: drop rows: %w", err)
	}
	u.debugListWrite("reconcile-expunge", folder, nil, "", beforeRows, beforeMod, beforeSize)
	u.adoptWritten(folder, written)
	return nil
}

// ensureUIDListLocked gives a folder with none a header-only list. A list
// recreated for a folder with mail gets no UIDVALIDITY: the sync seeds the index's.
func (u *userMailbox) ensureUIDListLocked(folder string, uidValidity uint32) error {
	if err := u.migrateLegacyUIDList(folder); err != nil {
		return err
	}
	path := u.uidListPath(folder)
	if _, err := statPath(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("maildir/uidlist: stat: %w", err)
	}
	if err := os.MkdirAll(u.controlFolderPath(folder), 0o700); err != nil {
		return fmt.Errorf("maildir/uidlist: mkdir control: %w", err)
	}
	return u.writeUIDListLocked(folder, &uidList{uidValidity: uidValidity})
}

// SetTestWriteSeams points the durability call and the pre-rename hook at a
// test's own. Both nil restores the real ones.
func SetTestWriteSeams(sync func(*os.File) error, beforeRename func(string)) {
	if sync == nil {
		sync = (*os.File).Sync
	}
	syncFile, beforeUIDListRename = sync, beforeRename
}

// listDebug gates every reading the rows need: the "before" side once cost a
// second parse of the whole list on every save (#1739).
func listDebug() bool {
	return slog.Default().Enabled(context.Background(), slog.LevelDebug)
}

// listStampNow is the list file's identity as it stands, for a debug line.
func (u *userMailbox) listStampNow(folder string) listStamp {
	fi, err := statPath(u.uidListPath(folder))
	if err != nil {
		return listStamp{}
	}
	return stampOf(fi)
}

// listStat is the file's identity for a debug row, without reading it.
func (u *userMailbox) listStat(folder string) (mtime, size int64) {
	fi, err := statPath(u.uidListPath(folder))
	if err != nil {
		return 0, 0
	}
	return fi.ModTime().UnixNano(), fi.Size()
}

// listRows counts the file, for the "after" side alone: the "before" side is
// the record set the writer already holds.
func (u *userMailbox) listRows(folder string) int {
	l, err := readUIDListFile(u.uidListPath(folder))
	if err != nil {
		return -1
	}
	return len(l.records)
}

// debugListWrite names who wrote what, and what the file looked like on both
// sides of the write. DEBUG, so it costs nothing until an operator asks.
func (u *userMailbox) debugListWrite(site, folder string, uids []uint32, base string, beforeRows int, beforeMod, beforeSize int64) {
	if !listDebug() {
		return
	}
	rows := u.listRows(folder)
	after := u.listStampNow(folder)
	slog.Debug("maildir: uidlist written",
		"site", site, "user", u.username, "folder", folder, "owner", u.owner,
		"uids", uids, "base", base,
		"rows_before", beforeRows, "rows_after", rows,
		"mtime_before", beforeMod, "mtime_after", after.mtime.UnixNano(),
		"size_before", beforeSize, "size_after", after.size,
		"ino_after", after.inode(), "ctime_after", after.ctimeNanos())
}

// debugListRead says whether a reader took the list off disk or off the cached
// snapshot the mtime and size validate, and how many rows it got (#1739).
func (u *userMailbox) debugListRead(folder, from string, rows int, st listStamp) {
	if !listDebug() {
		return
	}
	slog.Debug("maildir: uidlist read",
		"from", from, "user", u.username, "folder", folder, "owner", u.owner,
		"rows", rows, "mtime", st.mtime.UnixNano(), "size", st.size,
		"ino", st.inode(), "ctime", st.ctimeNanos())
}

// listParses counts the times the file was parsed, so "one parse per save" is a
// number a row asserts rather than a claim (#1739).
var listParses atomic.Int64

// ListParses returns the count, ResetListParses zeroes it. Test seams.
func ListParses() int  { return int(listParses.Load()) }
func ResetListParses() { listParses.Store(0) }

// syncDir flushes a directory entry, so a file published into it is found
// again after a crash. Test seam: the row counts the call, not the effect.
var syncDir = func(dir string) error {
	d, err := openPath(dir)
	if err != nil {
		return err
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		return serr
	}
	return cerr
}

// stampOfFileInfo is the list's stamp from a stat already taken.
func stampOfFileInfo(fi os.FileInfo) mailbox.MaildirStamp {
	mt := fi.ModTime()
	return mailbox.MaildirStamp{
		UIDListMtime:      uint32(mt.Unix()),
		UIDListMtimeNsecs: uint32(mt.Nanosecond()),
		UIDListSize:       uint32(fi.Size()),
	}
}
