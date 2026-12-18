package mailops

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SaveRequest is one message to store.
type SaveRequest struct {
	Body io.Reader
	Size int64
	// Flags are system flags, Keywords the rest.
	Flags, Keywords []string
	// Received is the INTERNALDATE; zero takes the time of the save.
	Received time.Time
	// QuotaFolder is the name the quota rules see; empty is the folder saved to.
	QuotaFolder string
	// GUID keeps a copy's identity (RFC 8474 §5.1); zero mints a new one.
	GUID [16]byte
	// UID is the uid asked for: taken when not below the folder's next one,
	// else the next one is given. Zero asks for none.
	UID uint32
	// QuotaChecked is a save whose batch the caller checked with CheckBatch.
	QuotaChecked bool
	// Sealed is Body already sealed for the destination folder by
	// mailcrypt.Rewrap (MAILCRYPT §14.5); Body stays the plaintext, which the
	// store counts and checks as for any save.
	Sealed *mailcrypt.Sealed
}

// Saved is what a save settled.
type Saved struct {
	Meta     *mailbox.MessageMeta
	Folder   *mailbox.Folder
	Filename string
}

// ShortBodyError is a body that ended before its declared size. Nothing is
// kept unless Orphaned: the partial body could not be removed.
type ShortBodyError struct {
	Got, Want int64
	Orphaned  bool
}

func (e *ShortBodyError) Error() string {
	return fmt.Sprintf("body under-delivered: %d of %d octets", e.Got, e.Want)
}

// UsageDelta is the size a message moves the quota by: its CRLF-counted size,
// or the stored one for a record written before that was known.
func UsageDelta(m *mailbox.MessageMeta) uint32 {
	if m.VSize > 0 {
		return m.VSize
	}
	return m.Size
}

// Save stores and records one message in folder of box, which may be another
// namespace's, then runs the hooks; a delivery's quota ran before its writes.
func (o *Ops) Save(box mailbox.Box, folder string, f *mailbox.Folder, req SaveRequest) (Saved, error) {
	if !o.Quota.delivery && !req.QuotaChecked {
		qf := req.QuotaFolder
		if qf == "" {
			qf = folder
		}
		if err := o.Quota.CheckSave(qf, req.Size); err != nil {
			return Saved{}, err
		}
	}
	if f == nil {
		var err error
		if f, err = box.Folder(folder, 0); err != nil {
			return Saved{}, fmt.Errorf("mailops/save open: %w", err)
		}
	}
	// Under keys: folder the folder's key exists before the body is sealed.
	if err := o.ensureFolderKey(box, folder); err != nil {
		return Saved{Folder: f}, fmt.Errorf("mailops/save: %w", err)
	}
	tSave := time.Now()
	// The store copies to EOF without checking the count, so a short body
	// would be kept truncated and answered as stored (#1129).
	counted := &countingReader{r: req.Body}
	// The conversation is read from the header block; only that is kept.
	var head headerCapture
	if o.cfg.Threads != nil {
		counted.r = io.TeeReader(req.Body, &head)
	}
	var body io.Reader = counted
	if req.Sealed != nil {
		body = mailcrypt.WithSealed(counted, req.Sealed)
	}
	received := req.Received
	var name string
	var vsize uint32
	var guid [16]byte
	var err error
	if received.IsZero() {
		received = time.Now()
		name, vsize, guid, err = box.Save(folder, body, 0, req.Size, req.Flags, req.Keywords, req.GUID)
	} else {
		name, vsize, guid, err = box.SaveReceived(folder, body, 0, req.Size, req.Flags, req.Keywords, req.GUID, received)
	}
	if err != nil {
		return Saved{Folder: f}, goneIfDeleted(box, folder, fmt.Errorf("mailops/save: %w", err))
	}
	if counted.n != req.Size {
		short := &ShortBodyError{Got: counted.n, Want: req.Size}
		if rmErr := box.Discard(folder, name, nil); rmErr != nil {
			short.Orphaned = true
			slog.Error(o.cfg.Protocol+": short body kept, removal failed",
				"folder", folder, "file", name, "err", rmErr)
		}
		return Saved{Folder: f}, short
	}
	tIndex := time.Now()
	m := &mailbox.MessageMeta{
		Flags: req.Flags, Keywords: req.Keywords, Size: uint32(req.Size), VSize: vsize,
		InternalDate: received, GUID: guid, WantUID: req.UID,
	}
	var named string
	if rn, ok := box.(savedNamer); ok {
		named, err = rn.RecordSavedNamed(f, folder, name, m)
	} else {
		err = box.RecordSaved(f, folder, name, m)
	}
	if err != nil {
		_ = box.Discard(folder, name, m)
		return Saved{Folder: f}, goneIfDeleted(box, folder, fmt.Errorf("mailops/save record: %w", err))
	}
	if named != "" {
		name = named
	} else if named, nerr := box.MessagePath(folder, m); nerr == nil {
		// A driver that named nothing in the cycle answers for the name.
		name = named
	}
	slog.Debug(o.cfg.Protocol+": save timing", "folder", folder, "uid", m.UID, "size", req.Size,
		"save_ms", tIndex.Sub(tSave).Milliseconds(), "index_ms", time.Since(tIndex).Milliseconds())
	// The folder's event goes with the thread record's lock request, which
	// follows it: one request to the lock service fewer (#2787).
	o.committedQuiet(box, f, locks.EventDelivered, UsageDelta(m), m.UID, m.GUID)
	o.recordThread(m.GUID, head.buf, o.messageEvent(box, f.Name, locks.EventDelivered, m.UID))
	// Written inside the thread record's lock hold when it took one. A save
	// whose record waited out a busy lock tries once more; any other waits as
	// every writer does.
	if o.threadLockMissed {
		o.threadLockMissed = false
		o.flushCountsNoWait()
	} else {
		o.FlushCounts()
	}
	return Saved{Meta: m, Folder: f, Filename: name}, nil
}

// savedNamer records a saved body and answers with the name the record cycle
// gave its file, so a delivery does not ask the driver to find it (#2639).
type savedNamer interface {
	RecordSavedNamed(f *mailbox.Folder, folder, saved string, m *mailbox.MessageMeta) (string, error)
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// goneIfDeleted names a save that failed because its folder was deleted
// under it as ErrFolderGone, whatever step noticed: the index, or a store
// lock file that went with the folder (#2838). Protocols answer it as a
// folder that is not there.
func goneIfDeleted(box mailbox.Box, folder string, err error) error {
	if errors.Is(err, mailbox.ErrFolderGone) {
		return err
	}
	if ok, ferr := box.FolderExists(folder); ferr != nil || ok {
		return err
	}
	return fmt.Errorf("%w: %w", &mailbox.FolderGoneError{Folder: folder}, err)
}
