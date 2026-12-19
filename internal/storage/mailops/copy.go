package mailops

import (
	"bytes"
	"fmt"
	"io"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// CopyRequest copies Msgs into a folder, keeping each GUID (RFC 8474), flags,
// keywords and INTERNALDATE, as IMAP COPY does.
type CopyRequest struct {
	Src, Dst         mailbox.Box
	SrcName, DstName string
	DstFolder        *mailbox.Folder
	Msgs             []*mailbox.MessageMeta
	// Read opens a body.
	Read func(*mailbox.MessageMeta) (io.ReadCloser, error)
	// Seal says whether a message's stored body is re-wrapped for the
	// destination under folder keys; nil is every message. A virtual
	// record's body is its copy's, which is not the source folder's.
	Seal func(*mailbox.MessageMeta) bool
}

// Copied is one message that reached the destination.
type Copied struct {
	Src   *mailbox.MessageMeta
	Saved Saved
}

// ReadError is a body that could not be read; Msg is the message.
type ReadError struct {
	Msg *mailbox.MessageMeta
	Err error
}

func (e *ReadError) Error() string {
	return fmt.Sprintf("mailops/copy read uid %d: %v", e.Msg.UID, e.Err)
}
func (e *ReadError) Unwrap() error { return e.Err }

// CopyIn copies the messages into the destination after one quota count for
// the batch, as the reference takes its limits once per copy. It stops at the
// first failure and answers what landed; a quota refusal copies nothing.
func (o *Ops) CopyIn(req CopyRequest) ([]Copied, error) {
	var batch, largest int64
	for _, m := range req.Msgs {
		size := int64(UsageDelta(m))
		batch += size
		largest = max(largest, size)
	}
	if err := o.Quota.CheckBatch(req.DstName, batch, int64(len(req.Msgs)), largest); err != nil {
		return nil, err
	}
	var out []Copied
	for _, m := range req.Msgs {
		rc, err := req.Read(m)
		if err != nil {
			return out, &ReadError{Msg: m, Err: err}
		}
		data, err := io.ReadAll(rc)
		rc.Close() //nolint:errcheck
		if err != nil {
			return out, &ReadError{Msg: m, Err: err}
		}
		// Under folder keys a copy between one user's folders re-wraps the
		// stored body's header for the destination (MAILCRYPT §14.5).
		var sealed *mailcrypt.Sealed
		if req.Seal == nil || req.Seal(m) {
			if sealed, err = o.SealedCopy(req.Src, req.SrcName, m, data, req.Dst, req.DstName); err != nil {
				return out, fmt.Errorf("mailops/copy re-wrap: %w", err)
			}
		}
		// RFC 8474 §5.1: the copy keeps the source's EMAILID.
		saved, err := o.Save(req.Dst, req.DstName, req.DstFolder, SaveRequest{
			Body: bytes.NewReader(data), Size: int64(len(data)), Flags: m.Flags, Keywords: m.Keywords,
			Received: m.InternalDate, GUID: m.GUID, QuotaChecked: true, Sealed: sealed,
		})
		if err != nil {
			return out, fmt.Errorf("mailops/copy: %w", err)
		}
		out = append(out, Copied{Src: m, Saved: saved})
	}
	return out, nil
}
