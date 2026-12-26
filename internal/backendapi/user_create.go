package backendapi

import (
	"context"
	"errors"
	"fmt"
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
	switch code, err := s.createStructure(r.Context(), uc, bundle, req.User); {
	case err != nil:
		apiError(w, err.Error(), code)
		return
	case code == http.StatusConflict:
		apiError(w, "the mailbox structure already exists", code)
		return
	}
	slog.Info("backendapi/user: mailbox structure created", "user", req.User)
	apiJSON(w, map[string]string{"status": "ok", "user": req.User})
}

// userCreateHeld is a test's seam once the user's create lock is held.
var userCreateHeld = func() {}

// createStructure makes the mailbox structure of uc's user: 200 when it made
// it, 409 when INBOX was already there, else the status of the error. A
// structure already there is answered without a lock; otherwise the user's
// create lock is taken and the check repeated under it.
func (s *Server) createStructure(ctx context.Context, uc *userContext, bundle *nsBundle, user string) (int, error) {
	there := func() (bool, error) {
		ok, err := bundle.box.FolderExists("INBOX")
		if err != nil {
			return false, fmt.Errorf("INBOX exists check: %w", err)
		}
		return ok, nil
	}
	if ok, err := there(); err != nil || ok {
		return conflictOr(ok), err
	}
	if s.opts.Locker != nil {
		lt := locktimes.Get()
		h, err := locks.Take(locks.WithSite(ctx, "admin-user-create"), s.opts.Locker,
			locks.UserCreateKey(user), uc.lockOwner(), lt.UserTTL, lt.UserWait)
		if err != nil {
			return http.StatusServiceUnavailable, fmt.Errorf("acquire user lock: %w", err)
		}
		defer h.Release() //nolint:errcheck
		userCreateHeld()
		if ok, err := there(); err != nil || ok {
			return conflictOr(ok), err
		}
	}
	// The lock must still be ours before the tree shows (#2835).
	if err := locks.Check(); err != nil {
		return http.StatusInternalServerError, fmt.Errorf("user lock lost: %w", err)
	}
	if err := bundle.materialise(); err != nil {
		return http.StatusInternalServerError, err
	}
	if _, err := bundle.mbox.Folder("INBOX", 0); err != nil {
		return http.StatusInternalServerError, fmt.Errorf("INBOX index: %w", err)
	}
	return http.StatusOK, nil
}

// conflictOr is 409 for a structure already there, else 500 for the error
// that came with it.
func conflictOr(there bool) int {
	if there {
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// errText is err's text, or fallback's when err is nil.
func errText(err, fallback error) string {
	if err != nil {
		return err.Error()
	}
	return fallback.Error()
}
