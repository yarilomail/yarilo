package backendapi

import (
	"net/http"
	"strings"
)

// registerAuthCacheRoutes registers the auth cache routes. The flush is passed
// to yarilo-auth over the master-protocol connection backend-api already holds.
func (s *Server) registerAuthCacheRoutes() {
	s.mux.Handle("POST /api/backend/auth/cache/flush", s.middleware(s.handleAuthCacheFlush))
}

// authCacheFlushRequest names the entries to evict. The masks field is not
// called user so the request is not forwarded to one user's backend: the cache
// belongs to yarilo-auth, not to a pod.
type authCacheFlushRequest struct {
	// Masks are user names or globs (`*`, `?`).
	Masks []string `json:"masks"`
	// All asks for a full flush. It is explicit so that a request whose masks
	// were lost does not empty the cache of every user.
	All bool `json:"all"`
}

type authCacheFlushResponse struct {
	Flushed uint32 `json:"flushed"`
}

// handleAuthCacheFlush evicts auth cache entries. A flush yarilo-auth reports
// as failed or incomplete answers 502 with its reason, which carries the count
// removed before it stopped.
func (s *Server) handleAuthCacheFlush(w http.ResponseWriter, r *http.Request) {
	var req authCacheFlushRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	masks := make([]string, 0, len(req.Masks))
	for _, m := range req.Masks {
		if m = strings.TrimSpace(m); m != "" {
			masks = append(masks, m)
		}
	}
	switch {
	case req.All && len(masks) > 0:
		apiError(w, "all and masks are exclusive", http.StatusBadRequest)
		return
	case !req.All && len(masks) == 0:
		apiError(w, "masks required; set all for a full flush", http.StatusBadRequest)
		return
	}
	if s.opts.AuthClient == nil {
		apiError(w, "auth cache flush requires backend_api.auth_master_addr", http.StatusServiceUnavailable)
		return
	}
	n, err := s.opts.AuthClient.CacheFlush(r.Context(), masks)
	if err != nil {
		apiError(w, err.Error(), http.StatusBadGateway)
		return
	}
	apiJSON(w, authCacheFlushResponse{Flushed: n})
}
