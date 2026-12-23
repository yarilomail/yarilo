package backendapi

import (
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"
	"unicode"

	"github.com/yarilomail/yarilo/v2/internal/warden"
)

// registerSessionRoutes registers session-control routes.
func (s *Server) registerSessionRoutes() {
	s.mux.Handle("POST /api/backend/sessions/kick", s.middleware(s.handleSessionsKick))
	s.mux.Handle("GET /api/backend/warden/dump", s.middleware(s.handleWardenDump))
	s.mux.Handle("POST /api/backend/warden/unblock", s.middleware(s.handleWardenUnblock))
}

type wardenUnblockRequest struct {
	IP   string `json:"ip"`
	User string `json:"user"`
}

type wardenUnblockResponse struct {
	IP   string `json:"ip,omitempty"`
	User string `json:"user,omitempty"`
	// Penalty is the count the address's penalty held, 0 when it had none.
	Penalty int `json:"penalty"`
	// Counters is how many connections the user's counters lost to match
	// the user's live sessions, 0 when they already matched.
	Counters int `json:"counters"`
}

// handleWardenUnblock clears an address's auth penalty, takes a user's
// connection counters down to the user's live sessions, or both. Nothing to
// clear is a 200 with zeros: the state asked for holds either way. One request
// to warden reaches all of it: the state is shared in Redis, and without Redis
// warden runs one replica.
func (s *Server) handleWardenUnblock(w http.ResponseWriter, r *http.Request) {
	var req wardenUnblockRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ip, user := strings.TrimSpace(req.IP), strings.TrimSpace(req.User)
	if ip == "" && user == "" {
		apiError(w, "unblock: ip, user or both required", http.StatusBadRequest)
		return
	}
	if ip != "" {
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			apiError(w, "unblock: ip: "+err.Error(), http.StatusBadRequest)
			return
		}
		ip = addr.String()
	}
	if strings.ContainsFunc(user, unicode.IsControl) {
		apiError(w, "unblock: user holds a control character", http.StatusBadRequest)
		return
	}
	if s.opts.WardenAddr == "" {
		apiError(w, "unblock: warden_addr not configured on backendapi", http.StatusServiceUnavailable)
		return
	}
	ac, err := warden.Dial(s.opts.WardenAddr, s.opts.WardenTLS, defaultKickDialTimeout)
	if err != nil {
		apiError(w, "unblock: warden dial: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer ac.Close()
	penalty, counters, err := ac.Unblock(ip, user)
	if err != nil {
		apiError(w, "unblock: "+err.Error(), http.StatusBadGateway)
		return
	}
	slog.Info("backendapi/warden: unblocked", "ip", ip, "user", user, "penalty", penalty, "counters", counters)
	apiJSON(w, wardenUnblockResponse{IP: ip, User: user, Penalty: penalty, Counters: counters})
}

// handleWardenDump returns the warden state snapshot: accounting
// counters with drift, penalty entries with remaining TTL.
func (s *Server) handleWardenDump(w http.ResponseWriter, _ *http.Request) {
	if s.opts.WardenAddr == "" {
		apiError(w, "dump: warden_addr not configured on backendapi", http.StatusServiceUnavailable)
		return
	}
	ac, err := warden.Dial(s.opts.WardenAddr, s.opts.WardenTLS, defaultKickDialTimeout)
	if err != nil {
		apiError(w, "dump: warden dial: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer ac.Close()

	d, err := ac.Dump()
	if err != nil {
		apiError(w, "dump: "+err.Error(), http.StatusBadGateway)
		return
	}
	apiJSON(w, d)
}

type sessionsKickRequest struct {
	// SessionID is the warden-issued id shown by `who`. The kick is
	// broadcast to all pods; only the owner reacts.
	SessionID string `json:"session_id"`
	// User is advisory, recorded for audit only.
	User string `json:"user"`
	// Protocols narrows the broadcast; empty = all channels.
	Protocols []string `json:"protocols,omitempty"`
}

type sessionsKickResponse struct {
	// EmittedTo lists channels the event was published on;
	// failed channels go to Errors.
	EmittedTo []string `json:"emitted_to"`
	Errors    []string `json:"errors,omitempty"`
}

// kickChannels: default kick:<protocol> fan-out set.
var kickChannels = []string{"imap", "pop3", "submission", "lmtp"}

// defaultKickDialTimeout bounds the warden dial so an outage
// cannot stall the HTTP request.
const defaultKickDialTimeout = 5 * time.Second

// handleSessionsKick EMITs the kick payload to each requested
// channel. Fire-and-forget: the response means "emitted", not
// "confirmed kicked".
func (s *Server) handleSessionsKick(w http.ResponseWriter, r *http.Request) {
	var req sessionsKickRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.SessionID) == "" {
		apiError(w, "session_id required", http.StatusBadRequest)
		return
	}
	if s.opts.WardenAddr == "" {
		apiError(w, "kick: warden_addr not configured on backendapi", http.StatusServiceUnavailable)
		return
	}

	targets := req.Protocols
	if len(targets) == 0 {
		targets = kickChannels
	}

	ac, err := warden.Dial(s.opts.WardenAddr, s.opts.WardenTLS, defaultKickDialTimeout)
	if err != nil {
		apiError(w, "kick: warden dial: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer ac.Close()

	resp := sessionsKickResponse{}
	for _, proto := range targets {
		channel := "kick:" + proto
		if err := ac.Emit(channel, req.SessionID); err != nil {
			slog.Warn("backendapi/kick: emit failed", "channel", channel, "err", err)
			resp.Errors = append(resp.Errors, channel+": "+err.Error())
			continue
		}
		resp.EmittedTo = append(resp.EmittedTo, channel)
	}

	if len(resp.EmittedTo) == 0 {
		apiError(w, "kick: all channels failed", http.StatusInternalServerError)
		return
	}
	slog.Info("backendapi/kick: emitted",
		"session", req.SessionID,
		"user", req.User,
		"channels", resp.EmittedTo,
		"failed", len(resp.Errors),
	)
	apiJSON(w, resp)
}
