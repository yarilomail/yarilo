package backendapi

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// handleUserCreate makes the mailbox structure of a user the userdb knows: the
// store's tree and the INBOX index entry. 200 when it made them, 409 when INBOX
// was already there, 404 for a user the userdb does not know, 503 when the
// userdb or the lock did not answer.
//
// An INBOX already there is answered without a lock. Otherwise the user's
// create lock is taken and the check repeated under it, so two calls at once
// give one 200 and one 409. Logins and deliveries keep making the same tree
// with Init, without this lock: it is idempotent.
func (s *Server) handleUserCreate(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.User == "" {
		apiError(w, "user required", http.StatusBadRequest)
		return
	}
	uc, err := s.openUserContextDeferred(req.User)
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
	exists := func() (bool, bool) {
		ok, err := bundle.box.FolderExists("INBOX")
		if err != nil {
			apiError(w, "INBOX exists check: "+err.Error(), http.StatusInternalServerError)
			return false, false
		}
		if ok {
			apiError(w, "the mailbox structure already exists", http.StatusConflict)
		}
		return ok, true
	}
	if there, ok := exists(); there || !ok {
		return
	}
	if s.opts.Locker != nil {
		lt := locktimes.Get()
		h, err := locks.Take(locks.WithSite(r.Context(), "admin-user-create"), s.opts.Locker,
			locks.UserCreateKey(req.User), uc.lockOwner(), lt.UserTTL, lt.UserWait)
		if err != nil {
			apiError(w, "acquire user lock: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer h.Release() //nolint:errcheck
		userCreateHeld()
		if there, ok := exists(); there || !ok {
			return
		}
	}
	// The lock must still be ours before the tree shows (#2835).
	if err := locks.Check(); err != nil {
		apiError(w, "user lock lost: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := bundle.materialise(); err != nil {
		apiError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if _, err := bundle.mbox.Folder("INBOX", 0); err != nil {
		apiError(w, "INBOX index: "+err.Error(), http.StatusInternalServerError)
		return
	}
	slog.Info("backendapi/user: mailbox structure created", "user", req.User)
	apiJSON(w, map[string]string{"status": "ok", "user": req.User})
}

// userCreateHeld is a test's seam once the user's create lock is held.
var userCreateHeld = func() {}

// errText is err's text, or fallback's when err is nil.
func errText(err, fallback error) string {
	if err != nil {
		return err.Error()
	}
	return fallback.Error()
}
