package backendapi

import (
	"fmt"
	"net/http"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// cachePurger is asserted at use: a backend without a cache answers 501.
type cachePurger interface {
	PurgeCache(folderID uint64) (carried int, reclaimed int64, err error)
}

type cachePurgeStats struct {
	Folder     string `json:"folder"`
	Carried    int    `json:"carried"`
	Reclaimed  int64  `json:"reclaimed_bytes"`
	DurationMs int64  `json:"duration_ms"`
}

// handleIndexCachePurge reclaims a folder's yarilo.index.cache now (#1030);
// expunges purge it on their own past mail_cache_purge_delete_percentage.
func (s *Server) handleIndexCachePurge(w http.ResponseWriter, r *http.Request) {
	var req optimizeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Folder == "" {
		apiError(w, errFolderRequired.Error(), http.StatusBadRequest)
		return
	}
	req.Folder = mailbox.NormalizeName(req.Folder, s.skipNFC())

	uc, err := s.openUserContextReadOnly(req.User)
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	defer uc.Close()
	bundle, err := uc.ns(s, req.Namespace)
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if bundle == nil {
		apiError(w, errNoMailHome.Error(), http.StatusNotFound)
		return
	}
	exists, err := bundle.box.FolderExists(req.Folder)
	if err != nil {
		apiError(w, "folder exists: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if !exists {
		apiError(w, errFolderNotFound.Error(), http.StatusNotFound)
		return
	}
	purger, ok := bundle.idx.(cachePurger)
	if !ok {
		apiError(w, "this index backend keeps no cache to purge", http.StatusNotImplemented)
		return
	}

	// A purge moves every offset, so it takes the lock the session-side
	// cache window takes.
	start := time.Now()
	if s.opts.Locker != nil {
		key := locks.MailboxKey(bundle.info.LockUser(), req.Folder)
		// Renewed for as long as the purge runs (#2835).
		h, lerr := locks.Take(locks.WithSite(r.Context(), "admin-cache-purge"), s.opts.Locker, key, uc.lockOwner(), locktimes.Get().IndexRebuildTTL, locktimes.Get().IndexRebuildWait)
		if lerr != nil {
			apiError(w, fmt.Sprintf("acquire mailbox lock: %v", lerr), http.StatusServiceUnavailable)
			return
		}
		// The purge's index writes check the hold before each commit.
		defer h.Release() //nolint:errcheck
	}
	folder, err := bundle.mbox.Folder(req.Folder, 0)
	if err != nil {
		apiError(w, "open folder: "+err.Error(), http.StatusInternalServerError)
		return
	}
	carried, reclaimed, err := purger.PurgeCache(folder.ID)
	if err != nil {
		apiError(w, "purge cache: "+err.Error(), http.StatusInternalServerError)
		return
	}
	apiJSON(w, cachePurgeStats{
		Folder:     folder.Name,
		Carried:    carried,
		Reclaimed:  reclaimed,
		DurationMs: time.Since(start).Milliseconds(),
	})
}
