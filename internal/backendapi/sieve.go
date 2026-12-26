package backendapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// registerSieveRoutes registers a user's Sieve scripts: the store and the
// checks ManageSieve uses, so a script written here is one PUTSCRIPT accepts.
func (s *Server) registerSieveRoutes() {
	s.mux.Handle("POST /api/backend/sieve/list", s.middleware(s.handleSieveList))
	s.mux.Handle("POST /api/backend/sieve/get", s.middleware(s.handleSieveGet))
	s.mux.Handle("POST /api/backend/sieve/put", s.middleware(s.handleSievePut))
	s.mux.Handle("POST /api/backend/sieve/delete", s.middleware(s.handleSieveDelete))
	s.mux.Handle("POST /api/backend/sieve/activate", s.middleware(s.handleSieveActivate))
}

type sieveRequest struct {
	User         string `json:"user"`
	Name         string `json:"name"`
	Script       string `json:"script"`
	IgnoreActive bool   `json:"ignore_active"`
}

type sieveScript struct {
	Name   string `json:"name"`
	Active bool   `json:"active"`
}

// sieveUser decodes the request, finds the user's home and mints the request
// id the store's lock is held under (#1670); false when it has answered.
func (s *Server) sieveUser(w http.ResponseWriter, r *http.Request, needName bool) (*sieveRequest, string, context.Context, bool) {
	if s.opts.Sieve.Store == nil {
		apiError(w, "sieve scripts not configured", http.StatusServiceUnavailable)
		return nil, "", nil, false
	}
	var req sieveRequest
	if !decodeJSON(w, r, &req) {
		return nil, "", nil, false
	}
	if req.User == "" {
		apiError(w, errUserRequired.Error(), http.StatusBadRequest)
		return nil, "", nil, false
	}
	if needName && !sieve.ValidScriptName(req.Name) {
		apiError(w, "invalid script name", http.StatusBadRequest)
		return nil, "", nil, false
	}
	ui, _, err := s.userInfo(req.User)
	switch {
	case errors.Is(err, errUserNotFound):
		apiError(w, err.Error(), http.StatusNotFound)
		return nil, "", nil, false
	case errors.Is(err, errUserdbUnavailable):
		apiError(w, err.Error(), http.StatusServiceUnavailable)
		return nil, "", nil, false
	case err != nil:
		apiError(w, err.Error(), http.StatusBadRequest)
		return nil, "", nil, false
	}
	return &req, ui.Home, locks.WithID(r.Context(), locks.NewID()), true
}

func (s *Server) handleSieveList(w http.ResponseWriter, r *http.Request) {
	req, home, ctx, ok := s.sieveUser(w, r, false)
	if !ok {
		return
	}
	st := s.opts.Sieve.Store
	names, err := st.ListScripts(ctx, req.User, home)
	if err != nil {
		apiError(w, "list: "+err.Error(), http.StatusInternalServerError)
		return
	}
	active, err := st.ActiveScriptName(ctx, req.User, home)
	if err != nil {
		apiError(w, "active: "+err.Error(), http.StatusInternalServerError)
		return
	}
	slices.Sort(names)
	out := make([]sieveScript, 0, len(names))
	for _, n := range names {
		out = append(out, sieveScript{Name: n, Active: n == active})
	}
	apiJSON(w, map[string]any{"user": req.User, "active": active, "scripts": out})
}

func (s *Server) handleSieveGet(w http.ResponseWriter, r *http.Request) {
	req, home, ctx, ok := s.sieveUser(w, r, true)
	if !ok {
		return
	}
	st := s.opts.Sieve.Store
	src, found, err := st.GetScript(ctx, req.User, home, req.Name)
	if err != nil {
		apiError(w, "get: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !found {
		apiError(w, "script does not exist", http.StatusNotFound)
		return
	}
	active, err := st.ActiveScriptName(ctx, req.User, home)
	if err != nil {
		apiError(w, "active: "+err.Error(), http.StatusInternalServerError)
		return
	}
	apiJSON(w, map[string]any{"user": req.User, "name": req.Name, "active": req.Name == active, "script": string(src)})
}

// handleSievePut writes a script that passes the PUTSCRIPT checks; a refused
// one is not written and the answer names the step and carries its text.
func (s *Server) handleSievePut(w http.ResponseWriter, r *http.Request) {
	req, home, ctx, ok := s.sieveUser(w, r, true)
	if !ok {
		return
	}
	st, src := s.opts.Sieve.Store, []byte(req.Script)
	err := s.opts.Sieve.Check(ctx, req.User, home, req.Name, src)
	var ce *sieve.CheckError
	switch {
	case errors.As(err, &ce):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": ce.Error(), "step": checkStepName(ce.Step)})
		return
	case err != nil:
		apiError(w, "check: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if err := st.SaveScript(ctx, req.User, home, req.Name, src); err != nil {
		apiError(w, "put: "+err.Error(), http.StatusInternalServerError)
		return
	}
	active, err := st.ActiveScriptName(ctx, req.User, home)
	if err != nil {
		apiError(w, "active: "+err.Error(), http.StatusInternalServerError)
		return
	}
	apiJSON(w, map[string]any{"user": req.User, "name": req.Name, "active": req.Name == active, "bytes": len(src)})
}

// handleSieveDelete refuses the active script, as DELETESCRIPT does, unless
// ignore_active: then the script is deactivated first.
func (s *Server) handleSieveDelete(w http.ResponseWriter, r *http.Request) {
	req, home, ctx, ok := s.sieveUser(w, r, true)
	if !ok {
		return
	}
	st := s.opts.Sieve.Store
	if !s.sieveExists(w, ctx, req, home) {
		return
	}
	active, err := st.ActiveScriptName(ctx, req.User, home)
	if err != nil {
		apiError(w, "active: "+err.Error(), http.StatusInternalServerError)
		return
	}
	wasActive := active == req.Name
	if wasActive && !req.IgnoreActive {
		apiError(w, "cannot delete the active script", http.StatusConflict)
		return
	}
	if wasActive {
		if err := st.Deactivate(ctx, req.User, home); err != nil {
			apiError(w, "deactivate: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if err := st.DeleteScript(ctx, req.User, home, req.Name); err != nil {
		apiError(w, "delete: "+err.Error(), http.StatusInternalServerError)
		return
	}
	apiJSON(w, map[string]any{"user": req.User, "name": req.Name, "deleted": true, "was_active": wasActive})
}

// handleSieveActivate makes name the active script; an empty name
// deactivates, as SETACTIVE "" does.
func (s *Server) handleSieveActivate(w http.ResponseWriter, r *http.Request) {
	req, home, ctx, ok := s.sieveUser(w, r, false)
	if !ok {
		return
	}
	st := s.opts.Sieve.Store
	if req.Name == "" {
		if err := st.Deactivate(ctx, req.User, home); err != nil {
			apiError(w, "deactivate: "+err.Error(), http.StatusInternalServerError)
			return
		}
		apiJSON(w, map[string]any{"user": req.User, "active": ""})
		return
	}
	if !sieve.ValidScriptName(req.Name) {
		apiError(w, "invalid script name", http.StatusBadRequest)
		return
	}
	if !s.sieveExists(w, ctx, req, home) {
		return
	}
	if err := st.SetActive(ctx, req.User, home, req.Name); err != nil {
		apiError(w, "activate: "+err.Error(), http.StatusInternalServerError)
		return
	}
	apiJSON(w, map[string]any{"user": req.User, "active": req.Name})
}

// sieveExists answers 404 for a script that is not stored, and for the
// reserved name, which no command reaches.
func (s *Server) sieveExists(w http.ResponseWriter, ctx context.Context, req *sieveRequest, home string) bool {
	st := s.opts.Sieve.Store
	if req.Name == st.DefaultScriptName() {
		apiError(w, "script does not exist", http.StatusNotFound)
		return false
	}
	_, found, err := st.GetScript(ctx, req.User, home, req.Name)
	if err != nil {
		apiError(w, "get: "+err.Error(), http.StatusInternalServerError)
		return false
	}
	if !found {
		apiError(w, "script does not exist", http.StatusNotFound)
		return false
	}
	return true
}

func checkStepName(step sieve.CheckStep) string {
	switch step {
	case sieve.StepName:
		return "name"
	case sieve.StepReserved:
		return "reserved"
	case sieve.StepQuota:
		return "quota"
	case sieve.StepCompile:
		return "compile"
	case sieve.StepForbidden:
		return "forbidden"
	default:
		return "redirect"
	}
}
