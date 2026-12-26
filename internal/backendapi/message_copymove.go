package backendapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// messageCopyMoveRequest copies or moves every message a query matches into
// one folder of User. The source is SourceUser's folders, or User's own.
type messageCopyMoveRequest struct {
	User        string `json:"user"`
	Namespace   string `json:"namespace"`
	Destination string `json:"destination"`
	SourceUser  string `json:"source_user"`
	Query       string `json:"query"`
}

func (s *Server) handleMessageCopy(w http.ResponseWriter, r *http.Request) {
	s.copyOrMove(w, r, false)
}

func (s *Server) handleMessageMove(w http.ResponseWriter, r *http.Request) {
	s.copyOrMove(w, r, true)
}

// openForWrite opens username's context and answers the refusal when it
// cannot: 404 for a user the userdb does not know, 503 for a userdb not
// reachable. A destination is opened deferred, as message/save opens one,
// so INBOX can be made for a user with no mail home yet.
func (s *Server) openForWrite(w http.ResponseWriter, username string, deferred bool) (*userContext, bool) {
	open := s.openUserContextSettled
	if deferred {
		open = s.openUserContextDeferred
	}
	uc, err := open(username)
	switch {
	case errors.Is(err, errUserNotFound):
		apiError(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errUserdbUnavailable):
		apiError(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		apiError(w, err.Error(), http.StatusBadRequest)
	default:
		return uc, true
	}
	return nil, false
}

func (s *Server) copyOrMove(w http.ResponseWriter, r *http.Request, move bool) {
	var req messageCopyMoveRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Destination == "" {
		apiError(w, "destination required", http.StatusBadRequest)
		return
	}
	q, err := search.ParseQuery(req.Query, time.Now())
	if err == nil && move {
		// A move removes what it takes, so it is held to the expunge rules.
		err = q.CheckExpunge()
	}
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	dstUC, ok := s.openForWrite(w, req.User, true)
	if !ok {
		return
	}
	defer dstUC.Close()
	dst, ok := readBundle(w, s, dstUC, req.Namespace)
	if !ok {
		return
	}
	dest := mailbox.NormalizeName(req.Destination, dst.info.SkipNFCNormalize)
	// INBOX and the configured mailboxes are made as a session's open makes
	// them; any other missing destination is an error, as in the reference.
	if exists, code, err := s.openFolder(r.Context(), dstUC, dst, req.User, dest); err != nil {
		apiError(w, "destination: "+err.Error(), code)
		return
	} else if !exists {
		apiError(w, "destination folder not found", http.StatusNotFound)
		return
	}
	dstFolder, err := dst.mbox.Folder(dest, 0)
	if err != nil {
		apiError(w, "open destination: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	src, same := dst, req.SourceUser == "" || req.SourceUser == req.User
	if !same {
		srcUC, ok := s.openForWrite(w, req.SourceUser, false)
		if !ok {
			return
		}
		defer srcUC.Close()
		if src, ok = readBundle(w, s, srcUC, req.Namespace); !ok {
			return
		}
	}
	entries, err := src.box.ListFolders()
	if err != nil {
		apiError(w, "list folders: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	noWriteDeadline(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	// One user's request writes through one set of ops: one quota count, one
	// set of pending index and notice flushes.
	dstOps := s.writeOps(dst)
	srcOps := dstOps
	if !same {
		srcOps = s.writeOps(src)
	}
	cm := &copyMoveStream{s: s, src: src, dst: dst, dest: dest, dstFolder: dstFolder, same: same, move: move,
		q: q, req: req, dstOps: dstOps, srcOps: srcOps,
		enc: json.NewEncoder(w), flush: http.NewResponseController(w).Flush}
	for _, name := range searchOrder(mailbox.SelectableNames(entries)) {
		if r.Context().Err() != nil {
			break
		}
		cm.folder(r, name)
	}
	if cm.total > 0 {
		route, msg := "message/copy", "backendapi: messages copied by a query"
		if move {
			route, msg = "message/move", "backendapi: messages moved by a query"
		}
		slog.Info(msg, "user", req.User, "source_user", src.info.Username,
			"route", route, "destination", dest, "messages", cm.total, "query", req.Query)
	}
}

type copyMoveStream struct {
	s              *Server
	src, dst       *nsBundle
	dest           string
	dstFolder      *mailbox.Folder
	same, move     bool
	q              *search.Query
	req            messageCopyMoveRequest
	dstOps, srcOps *mailops.Ops
	enc            *json.Encoder
	flush          func() error
	total          int
}

func (cm *copyMoveStream) line(v any) {
	if err := cm.enc.Encode(v); err != nil {
		slog.Debug("backendapi: message copy stream", "err", err)
	}
	_ = cm.flush()
}

// folder copies or moves one source folder's matches and answers one line; a
// failure is that folder's line and the walk goes on. The destination is not
// a source of its own user's request: a copy would double it and a move would
// put it onto itself.
func (cm *copyMoveStream) folder(r *http.Request, name string) {
	if cm.same && name == cm.dest {
		return
	}
	sep := namespaceSeparator(cm.src)
	if !cm.q.MayMatchIn(name, nil, sep) {
		return
	}
	box := cm.src.mbox
	f, err := box.Folder(name, 0)
	if err != nil {
		cm.line(map[string]any{"mailbox": name, "error": "open folder: " + err.Error()})
		return
	}
	if !cm.q.MayMatchIn(name, &f.GUID, sep) {
		return
	}
	// A move reads and expunges the source in one transaction: a record
	// another session changed in between is skipped, not expunged as read.
	var tx mailbox.BoxTx
	var msgs []*mailbox.MessageMeta
	if cm.move {
		if tx, err = box.Begin(f.ID); err == nil {
			defer tx.Rollback()
			msgs, err = tx.Messages(mailbox.SeqSet{})
		}
	} else {
		msgs, err = box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	}
	if err != nil {
		cm.line(map[string]any{"mailbox": name, "error": "read folder: " + err.Error()})
		return
	}
	hits, err := matchFolder(r, cm.s, box, cm.q, cm.src.info.Username, name, f, msgs, sep)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		cm.line(map[string]any{"mailbox": name, "error": err.Error()})
		return
	}
	if len(hits) == 0 {
		return
	}
	out := map[string]any{"mailbox": name, "mailbox-guid": fmt.Sprintf("%x", f.GUID[:])}
	var done int
	if cm.move {
		done, err = cm.moveFolder(box, f, name, tx, hits)
		out["moved"] = done
	} else {
		var copied []mailops.Copied
		copied, err = cm.dstOps.CopyIn(cm.copyRequest(box, name, hits))
		done = len(copied)
		out["copied"] = done
	}
	cm.total += done
	out["failed"] = len(hits) - done
	if err != nil {
		out["error"] = err.Error()
	}
	cm.line(out)
}

func (cm *copyMoveStream) copyRequest(box mailbox.Box, name string, hits []*mailbox.MessageMeta) mailops.CopyRequest {
	return mailops.CopyRequest{
		Src: box, Dst: cm.dst.mbox, SrcName: name, DstName: cm.dest, DstFolder: cm.dstFolder, Msgs: hits,
		Read: func(m *mailbox.MessageMeta) (io.ReadCloser, error) { return box.OpenMessage(name, m) },
	}
}

// moveFolder is IMAP MOVE for one source folder: each message reaches the
// destination before its source is expunged. Between two users the move
// adds to the destination's usage, so it is counted against its quota first.
func (cm *copyMoveStream) moveFolder(box mailbox.Box, f *mailbox.Folder, name string, tx mailbox.BoxTx,
	hits []*mailbox.MessageMeta) (int, error) {
	if !cm.same {
		var batch, largest int64
		for _, m := range hits {
			size := int64(mailops.UsageDelta(m))
			batch += size
			largest = max(largest, size)
		}
		if err := cm.dstOps.Quota.CheckBatch(cm.dest, batch, int64(len(hits)), largest); err != nil {
			return 0, err
		}
	}
	req := mailops.MoveRequest{
		Src: box, Dst: cm.dst.mbox, SrcFolder: f, DstFolder: cm.dstFolder, SrcName: name, DstName: cm.dest,
		Msgs: hits, Read: func(m *mailbox.MessageMeta) (io.ReadCloser, error) { return box.OpenMessage(name, m) },
	}
	moved, err := cm.dstOps.MoveIn(req)
	// What landed leaves the source even when a later message failed; the
	// source's quota, index and notices are its own user's.
	kept := cm.srcOps.ExpungeMoved(req, tx, moved)
	gone := 0
	for _, mv := range moved {
		if !kept[mv.Src.UID] {
			gone++
		}
	}
	if err == nil && gone < len(moved) {
		err = fmt.Errorf("%d moved message(s) were changed by another session and stay in the source too", len(moved)-gone)
	}
	return gone, err
}
