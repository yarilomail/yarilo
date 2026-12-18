package backendapi

import (
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// handleMessageSave stores the request body, a raw RFC 5322 message of
// Content-Length bytes, in a folder of a user, as a delivery stores it: the
// quota, the index, FTS and the threads see it, and it is sealed under the
// encryption the user has. The body is streamed, never held whole.
//
// Query: user, folder (INBOX when empty), received (RFC 3339, INTERNALDATE),
// guid (32 hex), uid (taken when not below the folder's next one). An INBOX
// that does not exist yet is made as user/create makes it; any other missing
// folder is 404. No Sieve runs.
func (s *Server) handleMessageSave(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close() //nolint:errcheck
	q := r.URL.Query()
	user, folder := q.Get("user"), q.Get("folder")
	if user == "" {
		apiError(w, "user required", http.StatusBadRequest)
		return
	}
	if folder == "" {
		folder = "INBOX"
	}
	if r.ContentLength <= 0 {
		apiError(w, "Content-Length with the message size required", http.StatusBadRequest)
		return
	}
	var req mailops.SaveRequest
	if v := q.Get("received"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			apiError(w, "received: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.Received = t
	}
	if v := q.Get("guid"); v != "" {
		b, err := hex.DecodeString(v)
		if err != nil || len(b) != len(req.GUID) {
			apiError(w, "guid: want 32 hex characters", http.StatusBadRequest)
			return
		}
		copy(req.GUID[:], b)
	}
	if v := q.Get("uid"); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n == 0 || n > mailbox.MaxUID {
			apiError(w, "uid: want a number from 1 to "+strconv.FormatUint(mailbox.MaxUID, 10), http.StatusBadRequest)
			return
		}
		req.UID = uint32(n)
	}
	// The size bound APPEND has, before a byte of the body is read.
	if qc := s.opts.Save.Quota; qc.Engine && qc.MailSize > 0 && r.ContentLength > qc.MailSize {
		apiError(w, (&mailops.RefusedError{Reason: mailops.RefusedMailSize, Size: r.ContentLength, Max: qc.MailSize}).Error(),
			http.StatusRequestEntityTooLarge)
		return
	}

	uc, err := s.openUserContextDeferred(user)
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
	bundle, err := uc.ns(s, "")
	if err != nil || bundle == nil {
		apiError(w, "open personal namespace: "+errText(err, errNoMailHome), http.StatusInternalServerError)
		return
	}
	folder = mailbox.NormalizeName(folder, bundle.info.SkipNFCNormalize)
	if err := mailbox.CheckName(bundle.box, folder); err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if folder == "INBOX" {
		if code, err := s.createStructure(r.Context(), uc, bundle, user); err != nil {
			apiError(w, err.Error(), code)
			return
		}
	} else if ok, err := bundle.box.FolderExists(folder); err != nil {
		apiError(w, "folder exists check: "+err.Error(), http.StatusInternalServerError)
		return
	} else if !ok {
		apiError(w, "folder not found", http.StatusNotFound)
		return
	}

	cfg := s.opts.Save
	cfg.Protocol, cfg.Locker, cfg.MetadataDict = "backend-api", s.opts.Locker, s.opts.MetadataDict
	ops := mailops.New(cfg, bundle.mbox, bundle.info)
	req.Body, req.Size = r.Body, r.ContentLength
	saved, err := ops.Save(bundle.mbox, folder, nil, req)
	var refused *mailops.RefusedError
	var short *mailops.ShortBodyError
	switch {
	case errors.As(err, &refused) && refused.Reason == mailops.RefusedMailSize:
		apiError(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	case errors.As(err, &refused):
		apiError(w, err.Error(), http.StatusInsufficientStorage)
		return
	case errors.As(err, &short), errors.Is(err, io.ErrUnexpectedEOF):
		// The connection ended before Content-Length bytes came.
		apiError(w, "body shorter than Content-Length: "+err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		apiError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	apiJSON(w, map[string]any{"status": "ok", "uid": saved.Meta.UID, "guid": mailbox.FormatObjectID(saved.Meta.GUID)})
}
