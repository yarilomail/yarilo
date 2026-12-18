package backendapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/nsopen"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/internal/userstate/subs"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// messageExpungeRequest expunges every message a query matches, whatever its
// flags; DeleteEmptyFolder also deletes and unsubscribes a folder it empties.
type messageExpungeRequest struct {
	User              string `json:"user"`
	Namespace         string `json:"namespace"`
	Query             string `json:"query"`
	DeleteEmptyFolder bool   `json:"delete_empty_folder"`
}

// writeOps is the protocols' write path for the bundle: the quota, FTS and
// thread wiring message/save has, so a removal here moves what a client's
// does.
func (s *Server) writeOps(bundle *nsBundle) *mailops.Ops {
	cfg := s.opts.Save
	cfg.Protocol, cfg.Locker, cfg.MetadataDict = "backend-api", s.opts.Locker, s.opts.MetadataDict
	return mailops.New(cfg, bundle.mbox, bundle.info)
}

func (s *Server) handleMessageExpunge(w http.ResponseWriter, r *http.Request) {
	var req messageExpungeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	q, err := search.ParseQuery(req.Query, time.Now())
	if err == nil {
		err = q.CheckExpunge()
	}
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	uc, err := s.openUserContextSettled(req.User)
	switch {
	case errors.Is(err, errUserNotFound):
		apiError(w, err.Error(), http.StatusNotFound)
		return
	case errors.Is(err, errUserdbUnavailable):
		apiError(w, err.Error(), http.StatusServiceUnavailable)
		return
	case err != nil:
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer uc.Close()
	bundle, ok := readBundle(w, s, uc, req.Namespace)
	if !ok {
		return
	}
	entries, err := bundle.box.ListFolders()
	if err != nil {
		apiError(w, "list folders: "+err.Error(), http.StatusServiceUnavailable)
		return
	}

	noWriteDeadline(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	ex := &expungeStream{s: s, uc: uc, bundle: bundle, q: q, req: req, ops: s.writeOps(bundle), entries: entries,
		enc: json.NewEncoder(w), flush: http.NewResponseController(w).Flush}
	for _, name := range searchOrder(mailbox.SelectableNames(entries)) {
		if r.Context().Err() != nil {
			break
		}
		ex.folder(r, name)
	}
	if ex.total > 0 {
		slog.Info("backendapi: messages expunged by a query",
			"user", req.User, "route", "message/expunge", "messages", ex.total, "query", req.Query)
	}
}

type expungeStream struct {
	s      *Server
	uc     *userContext
	bundle *nsBundle
	q      *search.Query
	req    messageExpungeRequest
	ops    *mailops.Ops
	// entries are the namespace's folders, for the children -d keeps.
	entries []mailbox.FolderEntry
	enc     *json.Encoder
	flush   func() error
	total   int
}

func (ex *expungeStream) line(v any) {
	if err := ex.enc.Encode(v); err != nil {
		slog.Debug("backendapi: message expunge stream", "err", err)
	}
	_ = ex.flush()
}

func (ex *expungeStream) fail(folder string, err error) {
	ex.line(map[string]any{"mailbox": folder, "error": err.Error()})
}

// expungeFolderFault is a test seam: an error it gives fails the folder as it
// is opened.
var expungeFolderFault = func(string) error { return nil }

// folder expunges one folder's matches under one hold and answers one line; a
// failure is that folder's line and the walk goes on, as the reference goes
// on to the next folder.
func (ex *expungeStream) folder(r *http.Request, name string) {
	sep := namespaceSeparator(ex.bundle)
	if !ex.q.MayMatchIn(name, nil, sep) {
		return
	}
	box := ex.bundle.mbox
	f, err := box.Folder(name, 0)
	if err == nil {
		err = expungeFolderFault(name)
	}
	if err != nil {
		ex.fail(name, fmt.Errorf("open folder: %w", err))
		return
	}
	if !ex.q.MayMatchIn(name, &f.GUID, sep) {
		return
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		ex.fail(name, fmt.Errorf("read folder: %w", err))
		return
	}
	fm := ex.s.opts.Search.Matcher(ex.q, ex.req.User, f, msgs, sep)
	var doomed []*mailbox.MessageMeta
	for i, m := range msgs {
		if r.Context().Err() != nil {
			return
		}
		raw := lazyRaw(box, name, m)
		saved := func() (time.Time, error) { return mailboxbase.SavedAt(box, name, m) }
		ok, err := fm.Match(search.Message{Seq: uint32(i + 1), Meta: m, Raw: raw.get, Saved: saved})
		if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
			mailcrypt.CountLocked("backend_api")
			ex.fail(name, errors.New("the user's key is locked: password mode"))
			return
		}
		if err != nil {
			ex.fail(name, fmt.Errorf("uid %d: %w", m.UID, err))
			return
		}
		if !ok {
			if ex.q.OldestOnly {
				break
			}
			continue
		}
		doomed = append(doomed, m)
	}
	if len(doomed) == 0 {
		return
	}
	// The protocols' expunge: one hold for the folder, the records and
	// bodies in the store's order, then quota, FTS, threads and the change
	// notice. A message a client removed after the walk is not there to
	// remove, and is no failure.
	removed, failed, err := ex.ops.ExpungeMarked(box, f, name, doomed)
	if err != nil {
		ex.fail(name, fmt.Errorf("expunge: %w", err))
		return
	}
	ex.total += len(removed)
	out := map[string]any{"mailbox": name, "mailbox-guid": fmt.Sprintf("%x", f.GUID[:]),
		"expunged": len(removed), "failed": failed, "deleted": false}
	if ex.req.DeleteEmptyFolder && failed == 0 && !strings.EqualFold(name, "INBOX") {
		deleted, err := ex.deleteIfEmpty(f, name)
		if err != nil {
			out["error"] = "delete the emptied folder: " + err.Error()
		}
		out["deleted"] = deleted
	}
	ex.line(out)
}

// deleteIfEmpty deletes a folder the expunge left with no message, through the
// path folder/delete takes, and drops its subscription. A folder something
// arrived in since, or one with a folder under it, is kept, and is no error:
// a delete takes a child with it on some stores (#2929).
func (ex *expungeStream) deleteIfEmpty(f *mailbox.Folder, name string) (bool, error) {
	if sep := namespaceSeparator(ex.bundle); sep != 0 {
		for _, e := range ex.entries {
			if strings.HasPrefix(e.Name, name+string(sep)) {
				return false, nil
			}
		}
	}
	left, err := ex.bundle.mbox.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		return false, err
	}
	if len(left) > 0 {
		return false, nil
	}
	b := ex.bundle
	store := ex.s.withKeyShares(nsopen.ACL(b.folderHome(), b.info, b.info.Username,
		locks.Owner(b.info.Username, b.info.LockID()), adminACLPolicy, ex.s.opts.Locker), b)
	if err := ex.ops.DeleteFolder(b.mbox, store, name, name); err != nil {
		var busy *mailops.FolderBusyError
		if errors.As(err, &busy) {
			return false, nil
		}
		return false, err
	}
	if err := ex.unsubscribe(name); err != nil {
		return true, err
	}
	return true, nil
}

// unsubscribe removes name's row from the file that keeps the namespace's
// subscriptions: its own, or the personal namespace's under its prefix.
func (ex *expungeStream) unsubscribe(name string) error {
	b := ex.bundle
	key := name
	if !b.spec.KeepsSubscriptions() {
		personal, ok := ex.uc.handles["personal"]
		if !ok || personal == nil {
			return nil
		}
		prefix := b.spec.Prefix
		if mailbox.PrefixIsOwnerTemplated(prefix) {
			prefix = strings.Replace(prefix, mailbox.OwnerVar, b.info.Username, 1)
		}
		key, b = prefix+name, personal
	}
	st := subs.New(b.folderControlRoot(), subsFileFor(b.spec),
		ex.uc.info.Username, ex.uc.lockOwner(), ex.s.opts.Locker)
	if err := st.Remove(key); err != nil {
		return err
	}
	ex.ops.Subscribed(name, false)
	return nil
}
