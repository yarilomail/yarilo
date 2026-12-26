package backendapi

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// registerWelcomeRoutes wires the welcome: the call that sends it, and the
// texts it sends, listed and read.
func (s *Server) registerWelcomeRoutes() {
	s.mux.Handle("POST /api/backend/user/welcome", s.middleware(s.handleUserWelcome))
	s.mux.Handle("POST /api/backend/welcome/template/list", s.middleware(s.handleWelcomeTemplateList))
	s.mux.Handle("POST /api/backend/welcome/template/get", s.middleware(s.handleWelcomeTemplateGet))
}

const errWelcomeOff = "welcome is not configured"

// welcomeHeld is a test's seam once the user's welcome lock is held.
var welcomeHeld = func() {}

// handleUserWelcome adds the welcome message to the INBOX of a user whose
// mailbox structure exists, once: 200 with its UID, 409 when the structure is
// missing or the user was welcomed already, 404 for a user the userdb does not
// know, 412 when the welcome is off, 503 when the userdb or the lock did not
// answer, 507 when the quota refused it.
func (s *Server) handleUserWelcome(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.User == "" {
		apiError(w, "user required", http.StatusBadRequest)
		return
	}
	if s.opts.Welcome == nil {
		apiError(w, errWelcomeOff, http.StatusPreconditionFailed)
		return
	}
	d := s.opts.MetadataDict
	if d == nil {
		apiError(w, "welcome: metadata dict not configured", http.StatusNotImplemented)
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
	switch ok, err := bundle.box.FolderExists("INBOX"); {
	case err != nil:
		apiError(w, "INBOX exists check: "+err.Error(), http.StatusInternalServerError)
		return
	case !ok:
		apiError(w, "mailbox structure does not exist; create it with user/create", http.StatusConflict)
		return
	}

	ctx := r.Context()
	if s.opts.Locker != nil {
		lt := locktimes.Get()
		h, err := locks.Take(locks.WithSite(ctx, "admin-user-welcome"), s.opts.Locker,
			locks.WelcomeKey(req.User), uc.lockOwner(), lt.UserTTL, lt.UserWait)
		if err != nil {
			apiError(w, "welcome busy for "+req.User+": "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer h.Release() //nolint:errcheck // the entry is written; the lock expires on its own
		welcomeHeld()
	}

	cfg := s.opts.Save
	cfg.Protocol, cfg.Locker, cfg.MetadataDict = "backend-api", s.opts.Locker, d
	op := &dict.OpSettings{Username: bundle.info.Username, HomeDir: bundle.info.Home}
	uid, err := welcome.Send(ctx, d, op, s.opts.Welcome, bundle.mbox, req.User, func(msg []byte) (uint32, error) {
		return s.saveWelcome(cfg, bundle, msg)
	})
	var refused *mailops.RefusedError
	switch {
	case errors.Is(err, welcome.ErrWelcomed):
		apiError(w, err.Error(), http.StatusConflict)
		return
	case errors.As(err, &refused):
		apiError(w, err.Error(), http.StatusInsufficientStorage)
		return
	case err != nil:
		apiError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	slog.Info("backendapi/user: welcomed", "user", req.User, "uid", uid)
	apiJSON(w, map[string]any{"status": "welcomed", "uid": uid})
}

// saveWelcome saves msg into INBOX as message/save does, the welcome lock
// still held.
func (s *Server) saveWelcome(cfg mailops.Config, bundle *nsBundle, msg []byte) (uint32, error) {
	if err := locks.Check(); err != nil {
		return 0, fmt.Errorf("welcome: %w", err)
	}
	ops := mailops.New(cfg, bundle.mbox, bundle.info)
	saved, err := ops.Save(bundle.mbox, "INBOX", nil, mailops.SaveRequest{Body: bytes.NewReader(msg), Size: int64(len(msg))})
	if err != nil {
		return 0, err
	}
	return saved.Meta.UID, nil
}

// handleWelcomeTemplateList answers the names that have a text: default and
// the domains with their own.
func (s *Server) handleWelcomeTemplateList(w http.ResponseWriter, _ *http.Request) {
	if s.opts.Welcome == nil {
		apiError(w, errWelcomeOff, http.StatusPreconditionFailed)
		return
	}
	names, err := s.opts.Welcome.List()
	if err != nil {
		apiError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if names == nil {
		names = []string{}
	}
	apiJSON(w, map[string]any{"templates": names})
}

type welcomeTemplateRequest struct {
	Name string `json:"name"`
}

// handleWelcomeTemplateGet answers one text as stored, message/rfc822: 404 for
// a name with none, 400 for a name no text can have.
func (s *Server) handleWelcomeTemplateGet(w http.ResponseWriter, r *http.Request) {
	var req welcomeTemplateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if s.opts.Welcome == nil {
		apiError(w, errWelcomeOff, http.StatusPreconditionFailed)
		return
	}
	if req.Name == "" {
		apiError(w, "name required: default or a domain", http.StatusBadRequest)
		return
	}
	b, err := s.opts.Welcome.Get(req.Name)
	switch {
	case errors.Is(err, welcome.ErrBadName):
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, welcome.ErrNoText):
		apiError(w, err.Error(), http.StatusNotFound)
		return
	case err != nil:
		apiError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "message/rfc822")
	_, _ = w.Write(b)
}
