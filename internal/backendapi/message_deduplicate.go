package backendapi

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/emersion/go-message/textproto"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// messageDeduplicateRequest expunges the later copies of a message among a
// query's matches, folder by folder: by GUID, or by the first Message-ID
// header when ByMessageID is set.
type messageDeduplicateRequest struct {
	User        string `json:"user"`
	Namespace   string `json:"namespace"`
	ByMessageID bool   `json:"by_message_id"`
	Query       string `json:"query"`
}

func (s *Server) handleMessageDeduplicate(w http.ResponseWriter, r *http.Request) {
	var req messageDeduplicateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	q, err := search.ParseQuery(req.Query, time.Now())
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
	enc, flush := json.NewEncoder(w), http.NewResponseController(w).Flush
	line := func(v any) {
		if err := enc.Encode(v); err != nil {
			slog.Debug("backendapi: message deduplicate stream", "err", err)
		}
		_ = flush()
	}
	ops := s.writeOps(bundle)
	total := 0
	for _, name := range searchOrder(mailbox.SelectableNames(entries)) {
		if r.Context().Err() != nil {
			break
		}
		total += dedupFolder(r, s, bundle, ops, q, req, name, line)
	}
	if total > 0 {
		slog.Info("backendapi: duplicates expunged by a query", "user", req.User, "route", "message/deduplicate",
			"by_message_id", req.ByMessageID, "messages", total, "query", req.Query)
	}
}

// dedupFolderFault is a test seam: an error it gives fails the folder as it
// is opened.
var dedupFolderFault = func(string) error { return nil }

// dedupKeyFault is a test seam: an error it gives for a message is that
// message's key failing to read.
var dedupKeyFault = func(uint32) error { return nil }

// dedupOpen opens a message for its key, through dedupKeyFault first.
func dedupOpen(box mailbox.Box, name string, m *mailbox.MessageMeta) (io.ReadCloser, error) {
	if err := dedupKeyFault(m.UID); err != nil {
		return nil, err
	}
	return box.OpenMessage(name, m)
}

// dedupFolder expunges the later copies among one folder's matches under one
// hold and answers its line. The first of a key in UID order stays; a message
// with no key is left alone. A key that cannot be read stops the folder there,
// and the copies found before it are still expunged, as the reference commits
// what it marked. It answers how many messages were expunged.
func dedupFolder(r *http.Request, s *Server, b *nsBundle, ops *mailops.Ops, q *search.Query,
	req messageDeduplicateRequest, name string, line func(any)) int {
	sep := namespaceSeparator(b)
	if !q.MayMatchIn(name, nil, sep) {
		return 0
	}
	box := b.mbox
	f, err := box.Folder(name, 0)
	if err == nil {
		err = dedupFolderFault(name)
	}
	if err != nil {
		line(map[string]any{"mailbox": name, "error": "open folder: " + err.Error()})
		return 0
	}
	if !q.MayMatchIn(name, &f.GUID, sep) {
		return 0
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		line(map[string]any{"mailbox": name, "error": "read folder: " + err.Error()})
		return 0
	}
	hits, err := matchFolder(r, s, box, q, req.User, name, f, msgs, sep)
	if r.Context().Err() != nil {
		return 0
	}
	if err != nil {
		line(map[string]any{"mailbox": name, "error": err.Error()})
		return 0
	}
	seen := make(map[string]struct{}, len(hits))
	var doomed []*mailbox.MessageMeta
	var stop error
	for _, m := range hits {
		key, err := dedupKey(box, name, m, req.ByMessageID)
		if err != nil {
			stop = fmt.Errorf("uid %d: %w", m.UID, err)
			break
		}
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			doomed = append(doomed, m)
			continue
		}
		seen[key] = struct{}{}
	}
	if len(doomed) == 0 && stop == nil {
		return 0
	}
	out := map[string]any{"mailbox": name, "mailbox-guid": fmt.Sprintf("%x", f.GUID[:]), "expunged": 0, "failed": 0}
	removed := 0
	if len(doomed) > 0 {
		done, failed, err := ops.ExpungeMarked(box, f, name, doomed)
		if err != nil {
			out["failed"] = len(doomed)
			out["error"] = "expunge: " + err.Error()
			line(out)
			return 0
		}
		removed = len(done)
		out["expunged"], out["failed"] = removed, failed
	}
	if stop != nil {
		out["error"] = stop.Error()
	}
	line(out)
	return removed
}

// dedupKey is what two copies share: the record's GUID, or the first
// Message-ID header as the header reader gives it, unfolded and trimmed.
// Empty is no key.
func dedupKey(box mailbox.Box, name string, m *mailbox.MessageMeta, byMessageID bool) (string, error) {
	if !byMessageID {
		if m.GUID == ([16]byte{}) {
			return "", nil
		}
		return mailbox.FormatObjectID(m.GUID), nil
	}
	rc, err := dedupOpen(box, name, m)
	if errors.Is(err, mailbox.ErrExpunged) {
		// Expunged since the search: nothing to compare, and not a failure.
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer rc.Close() //nolint:errcheck
	hdr, err := textproto.ReadHeader(bufio.NewReader(rc))
	if err != nil && hdr.Len() == 0 {
		return "", fmt.Errorf("read the header: %w", err)
	}
	return hdr.Get("Message-Id"), nil
}
