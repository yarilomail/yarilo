package backendapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"syscall"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"golang.org/x/time/rate"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// recordSplitter is a store whose records several folders can share (mdbox):
// a folder's reference gets a record of its own (MAILCRYPT §14.9).
type recordSplitter interface {
	SplitRecord(folder string, m *mailbox.MessageMeta, body []byte, repoint func(storageKey uint32) error) error
	PendingSplit() (folder string, ok bool, err error)
	ResumeSplit(rows func(folder string) (map[uint32]uint32, error)) (refcountLeft int, err error)
}

// resumeSplit finishes a split a stopped run left, under its folder's lock
// (MAILCRYPT §14.9).
func (s *Server) resumeSplit(ctx context.Context, job *cryptJob, req cryptRequest, sp recordSplitter, b *nsBundle) error {
	folder, ok, err := sp.PendingSplit()
	if err != nil || !ok {
		return err
	}
	h, err := locks.Take(locks.WithSite(ctx, "crypt-split"), s.opts.Locker, locks.MailboxKey(b.info.LockUser(), folder),
		locks.Owner(req.User, "backend-api-crypt"), cryptJobLease(), locktimes.Renew(cryptJobLease()))
	if err != nil {
		return fmt.Errorf("crypt: %s: folder lock: %w", folder, err)
	}
	defer h.Release() //nolint:errcheck
	left, err := sp.ResumeSplit(func(name string) (map[uint32]uint32, error) {
		f, err := b.mbox.Folder(name, 0)
		if err != nil {
			return nil, nil //nolint:nilerr // a folder gone names nothing
		}
		msgs, err := b.mbox.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
		if err != nil {
			return nil, err
		}
		out := make(map[uint32]uint32, len(msgs))
		for _, m := range msgs {
			out[m.UID] = m.MapUID
		}
		return out, nil
	})
	if err != nil {
		return err
	}
	job.mu.Lock()
	job.RefcountLeft += left
	job.mu.Unlock()
	return nil
}

// storePicker chooses a store record's rewrite by the folder its trailer
// names and its references; from is set to the state of a record it takes.
type storePicker func(key uint32, folder string, refs int, from *mailcrypt.State) (func(mailbox.RawBody) (bool, error), mailbox.BodyRewrite, bool)

// bytesBody is a body held in memory.
type bytesBody struct{ *io.SectionReader }

func (bytesBody) Close() error { return nil }

func newBytesBody(b []byte) bytesBody {
	return bytesBody{io.NewSectionReader(bytes.NewReader(b), 0, int64(len(b)))}
}

// splitRecord gives folder's reference to m a record sealed to the folder's
// key, under the folder's lock: the new body is written and verified, placed
// as a new record, the index entry moved to it, and only then does the old
// record lose the reference.
func (s *Server) splitRecord(ctx context.Context, view *mailcrypt.Layer, sp recordSplitter, b *nsBundle, driver string,
	req cryptRequest, ns, folder string, folderID uint64, m *mailbox.MessageMeta, from mailcrypt.State, firsts firstSplits) (rewriteOutcome, error) {
	tails, ok := b.idx.(mailbox.TailRepairer)
	if !ok {
		return rewriteFailed, fmt.Errorf("crypt: the %s index moves no record to a new storage key", driver)
	}
	h, err := locks.Take(locks.WithSite(ctx, "crypt-split"), s.opts.Locker, locks.MailboxKey(b.info.LockUser(), folder),
		locks.Owner(req.User, "backend-api-crypt"), cryptJobLease(), locktimes.Renew(cryptJobLease()))
	if err != nil {
		return rewriteFailed, fmt.Errorf("crypt: %s: folder lock: %w", folder, err)
	}
	defer h.Release() //nolint:errcheck
	// Under the lock: the folder still names this record.
	got, err := b.mbox.Messages(folderID, mailbox.SeqSet{{From: m.UID, To: m.UID}})
	if err != nil {
		return rewriteFailed, err
	}
	if len(got) != 1 || got[0].MapUID != m.MapUID {
		mailcrypt.CountReencryptFailed(driver, "vanished")
		return rewriteSkipped, nil
	}
	err = splitOne(view, sp, tails, b, req.To, folder, folderID, got[0], firsts)
	reason := ""
	switch {
	case err == nil:
		mailcrypt.CountReencrypted(driver, from)
		return rewriteDone, nil
	case errors.Is(err, syscall.ENOSPC):
		mailcrypt.CountReencryptFailed(driver, "nospace")
		slog.Error("backendapi/crypt: no space left, the run stops", "user", req.User, "namespace", ns, "folder", folder, "uid", m.UID, "err", err)
		return rewriteFailed, errNoSpace
	case errors.Is(err, mailbox.ErrExpunged):
		mailcrypt.CountReencryptFailed(driver, "vanished")
		return rewriteSkipped, nil
	case errors.Is(err, errVerify):
		reason = "verify"
	case errors.Is(err, errRead):
		reason = "read"
	default:
		reason = "write"
	}
	mailcrypt.CountReencryptFailed(driver, reason)
	slog.Error("backendapi/crypt: message left as it was", "user", req.User, "namespace", ns, "folder", folder,
		"uid", m.UID, "reason", reason, "err", err)
	return rewriteFailed, nil
}

// firstSplits are the shared plaintext records a run has sealed once, by
// their old storage key: the first folder's new record, which every other
// folder's record re-wraps (MAILCRYPT §14.9).
type firstSplits map[uint32]firstSplit

type firstSplit struct {
	folder string
	view   *mailcrypt.Layer
	meta   mailbox.MessageMeta
}

func splitOne(view *mailcrypt.Layer, sp recordSplitter, tails mailbox.TailRepairer, b *nsBundle, to, folder string, folderID uint64, m *mailbox.MessageMeta, firsts firstSplits) error {
	raw, err := b.mbox.RawMessage(folder, m)
	if err != nil {
		return err
	}
	plain := !isAge(raw)
	var src *sealedSource
	if first, ok := firsts[m.MapUID]; ok && plain && to == "age" {
		if body, ferr := b.mbox.RawMessage(first.folder, &first.meta); ferr == nil {
			defer body.Close() //nolint:errcheck
			src = &sealedSource{body: body, from: first.view}
		}
	}
	bw := bodyRewriteFrom(view, to, src)
	var nb bytes.Buffer
	_, _, err = bw.Fill(raw, &nb)
	_ = raw.Close()
	if err != nil {
		return err
	}
	if err := bw.Verify(newBytesBody(nb.Bytes())); err != nil {
		return err
	}
	return sp.SplitRecord(folder, m, nb.Bytes(), func(key uint32) error {
		_, err := tails.RepairRecordTails(folderID, map[uint32]mailbox.RecordTail{
			m.UID: {MapUID: key, SaveDate: m.SaveDate, VSize: m.VSize, GUID: m.GUID},
		})
		if err == nil && plain && to == "age" && src == nil {
			first := *m
			first.MapUID = key
			firsts[m.MapUID] = firstSplit{folder: folder, view: view, meta: first}
		}
		return err
	})
}

// storePick is the store pass's choice when folder keys are read. Under keys:
// folder it takes records with no reference only, each to the key of the
// folder its trailer names, and leaves, counted, one whose folder is gone;
// the folders' own records were split above. Under keys: global it takes
// every record through its trailer folder's view, the layer itself for a
// folder that is gone.
func (s *Server) storePick(ctx context.Context, job *cryptJob, req cryptRequest, layer *mailcrypt.Layer, b *nsBundle,
	entries []mailbox.FolderEntry, limiter *rate.Limiter) storePicker {
	names := map[string]bool{}
	for _, e := range entries {
		if e.Selectable {
			names[e.Name] = true
		}
	}
	folderKeys := layer.FolderKeys()
	views := map[string]*mailcrypt.Layer{}
	return func(key uint32, folder string, refs int, from *mailcrypt.State) (func(mailbox.RawBody) (bool, error), mailbox.BodyRewrite, bool) {
		if folderKeys && refs > 0 {
			return nil, mailbox.BodyRewrite{}, false
		}
		v, ok := views[folder]
		if !ok {
			switch {
			case names[folder]:
				var err error
				if v, err = s.cryptFolderView(layer, b, folder, folderKeys); err != nil {
					slog.Error("backendapi/crypt: folder key unreadable, its store records left", "user", req.User, "folder", folder, "err", err)
					return nil, mailbox.BodyRewrite{}, false
				}
			case folderKeys:
				job.leftNoFolder(key)
				return nil, mailbox.BodyRewrite{}, false
			default:
				v = layer
			}
			views[folder] = v
		}
		needs := func(body mailbox.RawBody) (bool, error) {
			st, err := v.Probe(body)
			if err != nil {
				return false, fmt.Errorf("%w: %w", errRead, err)
			}
			if st == mailcrypt.StateNoKey {
				return false, nil
			}
			*from = st
			return req.wants(st), nil
		}
		return needs, limitedBody(ctx, bodyRewrite(v, req.To), limiter), true
	}
}

// leftNoFolder counts a store record left because its folder is gone, once
// however many passes see it.
func (j *cryptJob) leftNoFolder(key uint32) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.leftKeys == nil {
		j.leftKeys = map[uint32]bool{}
	}
	if !j.leftKeys[key] {
		j.leftKeys[key] = true
		j.LeftNoFolder++
	}
}
