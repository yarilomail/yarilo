package backendapi

import (
	"log/slog"
	"net/http"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
)

// statusWriter keeps the status a handler answered.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// dropsCounts runs a handler that changes folder counts outside mailops, then
// drops the user's count summary under the user's thread lock: the delivery
// counts every folder from its index until mailops writes rows again (#2812).
func (s *Server) dropsCounts(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user := requestUser(r)
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next(sw, r)
		if user == "" || sw.status >= 300 {
			return
		}
		uc, err := s.openUserContextReadOnly(user)
		if err != nil {
			slog.Warn("backendapi: folder count summary not dropped", "user", user, "err", err)
			return
		}
		defer uc.Close()
		if b, ok := uc.handles["personal"]; ok {
			if r, ok := b.box.(interface{ StoreRoot() string }); ok && r.StoreRoot() != "" {
				if err := mailops.DropSummary(s.opts.Locker, user, r.StoreRoot()); err != nil {
					slog.Warn("backendapi: folder count summary not dropped", "user", user, "err", err)
				}
			}
		}
	}
}
