package backendapi

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// registerAutoexpungeRoutes wires the run of one user's folder expunge rules:
// the command a schedule calls for the mailboxes no session or delivery
// touches.
func (s *Server) registerAutoexpungeRoutes() {
	s.mux.Handle("POST /api/backend/autoexpunge/run", s.middleware(s.handleAutoexpungeRun))
}

// autoexpungeFolder is one folder the run expunged from, or failed on.
type autoexpungeFolder struct {
	Namespace string `json:"namespace"`
	Folder    string `json:"folder"`
	Expunged  int    `json:"expunged"`
	ByCount   int    `json:"by_count"`
	ByAge     int    `json:"by_age"`
	Error     string `json:"error,omitempty"`
}

// autoexpungeAnswer is the run's answer: Rules is how many configured rules
// the user's namespaces carry, so "nothing to do" is told from "nothing
// configured"; Busy says another process was running them for the user.
type autoexpungeAnswer struct {
	User     string              `json:"user"`
	Rules    int                 `json:"rules"`
	Expunged int                 `json:"expunged"`
	Busy     bool                `json:"busy"`
	NoHome   bool                `json:"no_home"`
	Folders  []autoexpungeFolder `json:"folders"`
}

// handleAutoexpungeRun runs the user's rules over every namespace that has
// some, as a session's end does: 200 with what each folder lost, or with
// no_home for a user whose mail home is not there yet (nothing to expunge, and
// nothing is made); 404 for a user the userdb does not know, 503 when the
// userdb did not answer.
func (s *Server) handleAutoexpungeRun(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.User == "" {
		apiError(w, "user required", http.StatusBadRequest)
		return
	}
	out := autoexpungeAnswer{User: req.User, Folders: []autoexpungeFolder{}}
	uc, err := s.openUserContextSettled(req.User)
	switch {
	case errors.Is(err, errNoMailHome):
		out.NoHome = true
		apiJSON(w, out)
		return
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
	for _, spec := range s.opts.Namespaces {
		rules := autoexpunge.Rules(spec.AutoMailboxes())
		if len(rules) == 0 {
			continue
		}
		out.Rules += len(rules)
		// The namespace owning the account's store is the one the context
		// opened first; any other opens by its slug.
		name, personal := slugFor(spec), strings.EqualFold(spec.Type, "personal") && !s.ownsStore(spec)
		if personal {
			name = "personal"
		}
		b, err := uc.ns(s, name)
		if err == nil && b == nil {
			err = errNoMailHome
		}
		if err != nil {
			if personal && errors.Is(err, errNoMailHome) {
				out.NoHome = true
				continue
			}
			if personal {
				apiError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			out.Folders = append(out.Folders, autoexpungeFolder{Namespace: name, Error: err.Error()})
			continue
		}
		run := autoexpunge.Runner{
			Box: b.mbox, Ops: s.writeOps(b), Rules: rules, Batch: s.opts.AutoexpungeBatch, StampSkew: s.opts.AutoexpungeStampSkew,
			Locker: s.opts.Locker, LockOwner: uc.lockOwner(),
			LockTTL: locktimes.Get().UserTTL, Trigger: autoexpunge.TriggerCommand,
		}
		res := run.Run(r.Context())
		out.Busy = out.Busy || res.Busy
		for _, f := range res.Folders {
			line := autoexpungeFolder{Namespace: name, Folder: f.Name, Expunged: f.Expunged(), ByCount: f.ByCount, ByAge: f.ByAge}
			if f.Err != nil {
				line.Error = f.Err.Error()
			}
			out.Expunged += line.Expunged
			out.Folders = append(out.Folders, line)
		}
	}
	if out.Busy {
		slog.Debug("backendapi: autoexpunge left to the process running it", "user", req.User)
	}
	apiJSON(w, out)
}
