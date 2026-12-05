package backendapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
)

// userKeyPasswordRequest is the body of POST /crypt/user-key/password. The
// passwords travel here and nowhere else: not in the URL, not in a header,
// not in a log line, an error text or a metric label (MAILCRYPT §14.8).
type userKeyPasswordRequest struct {
	User string `json:"user"`
	Old  string `json:"old"`
	New  string `json:"new"`
}

// maxPasswordBody bounds the request: a user name and two passwords.
const maxPasswordBody = 16 << 10

// handleUserKeyPassword re-wraps a user's key from the old login password to
// the new one under user_key: password, as an operator's panel does when it
// changes the password (MAILCRYPT §14.4, §14.8). 200 done; 403 the old
// password does not open the key; 409 the user has no password-wrapped key,
// or the key is busy with a job.
func (s *Server) handleUserKeyPassword(w http.ResponseWriter, r *http.Request) {
	var req userKeyPasswordRequest
	// Decoded by hand, with an error text of our own: the decoder's names the
	// character it stopped at, and that character may be a password's.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPasswordBody+1))
	if err != nil || len(body) > maxPasswordBody || json.Unmarshal(body, &req) != nil {
		apiError(w, "the body is not a {user, old, new} object", http.StatusBadRequest)
		return
	}
	clear(body)
	if req.User == "" || req.Old == "" || req.New == "" {
		apiError(w, "user, old and new are required", http.StatusBadRequest)
		return
	}
	if s.cryptJobRunning(req.User) {
		apiError(w, "the user's key is busy with a crypt job; try again when it ends", http.StatusConflict)
		return
	}
	uc, err := s.openUserContextDeferred(req.User)
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer uc.Close()
	bundle, err := uc.ns(s, "")
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, bundle.mbox, bundle.info)
	err = ops.ChangeUserKeyPassword(bundle.mbox, []byte(req.Old), []byte(req.New))
	switch {
	case err == nil:
		slog.Info("backendapi: user key re-wrapped to a new password", "user", req.User)
		apiJSON(w, map[string]any{"status": "ok"})
	case errors.Is(err, keyfile.ErrWrongPassword):
		apiError(w, "the old password does not open the user's key", http.StatusForbidden)
	case errors.Is(err, mailcrypt.ErrNoPasswordKey):
		apiError(w, "the user has no key wrapped by a password", http.StatusConflict)
	default:
		slog.Warn("backendapi: user key password change failed", "user", req.User, "err", err)
		apiError(w, "the user's key was not changed", http.StatusInternalServerError)
	}
}

// cryptJobRunning reports whether a crypt job of any kind runs for user.
func (s *Server) cryptJobRunning(user string) bool {
	s.crypt.mu.Lock()
	defer s.crypt.mu.Unlock()
	for _, kind := range []cryptKind{cryptStatus, cryptReencrypt} {
		if j := s.crypt.byUser[jobKey(user, kind)]; j != nil {
			j.mu.Lock()
			running := j.State == "running"
			j.mu.Unlock()
			if running {
				return true
			}
		}
	}
	return false
}
