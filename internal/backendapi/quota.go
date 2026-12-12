package backendapi

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"

	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/quota"
)

func (s *Server) registerQuotaRoutes() {
	s.mux.Handle("GET /api/backend/quota/show", s.middleware(s.handleQuotaShow))
	s.mux.Handle("POST /api/backend/quota/recalc", s.middleware(s.dropsCounts(s.handleQuotaRecalc)))
	s.mux.Handle("GET /api/backend/quota/clone/list", s.middleware(s.handleQuotaCloneList))
	s.mux.Handle("GET /api/backend/quota/clone/get", s.middleware(s.handleQuotaCloneGet))
}

// handleQuotaCloneList returns the configured quota_clone backend names.
// GET /api/backend/quota/clone/list
func (s *Server) handleQuotaCloneList(w http.ResponseWriter, _ *http.Request) {
	backends := make([]string, 0, len(s.opts.QuotaCloneDicts))
	backends = append(backends, s.opts.QuotaCloneDicts...)
	apiJSON(w, map[string]any{"backends": backends})
}

type quotaCloneGetResponse struct {
	Backend       string `json:"backend"`
	User          string `json:"user"`
	StorageBytes  int64  `json:"storage_bytes"`
	StorageFound  bool   `json:"storage_found"`
	Messages      int64  `json:"messages"`
	MessagesFound bool   `json:"messages_found"`
	// Malformed lists any key present in the dict whose value was not a valid
	// integer - the exact "divergent target" symptom this endpoint exists to
	// surface, so it must never be silently reported as a legitimate 0.
	Malformed []string `json:"malformed,omitempty"`
}

// handleQuotaCloneGet reads a mailbox's mirrored usage from one clone backend.
// GET /api/backend/quota/clone/get?backend=<name>&user=<user>
//
// backend is restricted to the configured clone list - this is a focused
// inspection of the quota_clone fan-out, not an arbitrary dict reader (that is
// `dict get`). The value is an advisory mirror; authoritative usage is
// /quota/show, summed from the index. Storage and messages are reported
// independently (a partial mirror is a real state) and a non-numeric value is
// flagged, not silently zeroed.
func (s *Server) handleQuotaCloneGet(w http.ResponseWriter, r *http.Request) {
	backend := r.URL.Query().Get("backend")
	user := r.URL.Query().Get("user")
	if backend == "" || user == "" {
		apiError(w, "backend and user required", http.StatusBadRequest)
		return
	}
	if !slices.Contains(s.opts.QuotaCloneDicts, backend) {
		apiError(w, "not a configured quota_clone backend: "+backend, http.StatusBadRequest)
		return
	}
	d, ok := s.opts.Dicts[backend]
	if !ok {
		apiError(w, "clone dict not open: "+backend, http.StatusInternalServerError)
		return
	}
	set := &dict.OpSettings{Username: user}
	resp := quotaCloneGetResponse{Backend: backend, User: user}
	for _, kv := range []struct {
		key string
		val *int64
		fnd *bool
	}{
		{quota.KeyStorage, &resp.StorageBytes, &resp.StorageFound},
		{quota.KeyMessages, &resp.Messages, &resp.MessagesFound},
	} {
		n, found, malformed, err := lookupInt(r.Context(), d, set, kv.key)
		if err != nil {
			apiError(w, "lookup "+kv.key+": "+err.Error(), http.StatusInternalServerError)
			return
		}
		*kv.val, *kv.fnd = n, found
		if malformed {
			resp.Malformed = append(resp.Malformed, kv.key)
		}
	}
	apiJSON(w, resp)
}

// lookupInt reads a per-user dict key and parses its value as a decimal int64.
// A missing/NULL key is (0, false, false, nil); a present-but-non-numeric value
// is (0, true, true, nil) so the caller can flag the divergence rather than
// report a legitimate-looking 0.
func lookupInt(ctx context.Context, d dict.Dict, set *dict.OpSettings, key string) (value int64, found, malformed bool, err error) {
	vals, found, err := d.Lookup(ctx, set, key)
	if err != nil {
		return 0, false, false, err
	}
	if !found || len(vals) == 0 {
		return 0, false, false, nil
	}
	n, perr := strconv.ParseInt(string(vals[0]), 10, 64)
	if perr != nil {
		return 0, true, true, nil
	}
	return n, true, false, nil
}

// userCountUsage sums the authoritative index-derived usage across a user's
// personal-namespace folders (the count backend). Shared by /show and /recalc.
func (s *Server) userCountUsage(user, namespace string) (quota.Usage, quota.Limits, error) {
	uc, err := s.openUserContextSettled(user)
	if err != nil {
		return quota.Usage{}, quota.Limits{}, err
	}
	defer uc.Close()
	bundle, err := uc.ns(s, namespace)
	if err != nil {
		return quota.Usage{}, quota.Limits{}, err
	}
	if bundle == nil {
		return quota.Usage{}, quota.Limits{}, errNoMailHome
	}
	folders, err := bundle.box.ListFolders()
	if err != nil {
		return quota.Usage{}, quota.Limits{}, err
	}
	var limits quota.Limits
	if s.opts.AuthClient != nil {
		if pui, uerr := s.opts.AuthClient.Userdb(context.Background(), user); uerr == nil && pui != nil {
			limits = quota.ParseRules(pui.QuotaRules)
		}
	}
	names := mailbox.SelectableNames(folders)
	// Each folder settled first, as the reference's count backend syncs before
	// it reads a size (the reference counts what it reads a size of): stored mail counts (#2391).
	for _, name := range names {
		_, _ = bundle.mbox.Folder(name, 0)
	}
	return quota.CountUsage(bundle.mbox, names, limits), limits, nil
}

type quotaShowResponse struct {
	User           string `json:"user"`
	StorageValue   int64  `json:"storage_value"`   // used storage in KiB (RFC 9208 STORAGE unit)
	StorageLimit   int64  `json:"storage_limit"`   // limit in KiB; -1 = unlimited
	StoragePercent int    `json:"storage_percent"` // 0 when unlimited
	MessageValue   int64  `json:"message_value"`   // used message count
	MessageLimit   int64  `json:"message_limit"`   // -1 = unlimited
	MessagePercent int    `json:"message_percent"` // 0 when unlimited
}

// handleQuotaShow returns the current usage and configured limits for a user.
// GET /api/backend/quota/show?user=alice@example.com
func (s *Server) handleQuotaShow(w http.ResponseWriter, r *http.Request) {
	user := r.URL.Query().Get("user")
	if user == "" {
		apiError(w, "missing user parameter", http.StatusBadRequest)
		return
	}
	u, limits, err := s.userCountUsage(user, "")
	if err != nil {
		apiError(w, "quota show: "+err.Error(), http.StatusInternalServerError)
		return
	}
	storageKiB := quota.StorageBytesToKiB(u.StorageBytes)
	limitKiB := int64(-1)
	storagePct := 0
	if limits.StorageBytes > 0 {
		limitKiB = int64(quota.StorageBytesToKiB(limits.StorageBytes))
		if limitKiB > 0 {
			storagePct = int(int64(storageKiB) * 100 / limitKiB)
		}
	}
	msgLimit := int64(-1)
	msgPct := 0
	if limits.Messages > 0 {
		msgLimit = limits.Messages
		if msgLimit > 0 {
			msgPct = int(u.Messages * 100 / msgLimit)
		}
	}
	apiJSON(w, quotaShowResponse{
		User:           user,
		StorageValue:   int64(storageKiB),
		StorageLimit:   limitKiB,
		StoragePercent: storagePct,
		MessageValue:   u.Messages,
		MessageLimit:   msgLimit,
		MessagePercent: msgPct,
	})
}

type quotaRecalcRequest struct {
	User      string `json:"user"`
	Namespace string `json:"namespace"`
}

type quotaRecalcResponse struct {
	User         string `json:"user"`
	StorageBytes int64  `json:"storage_bytes"`
	Messages     int64  `json:"messages"`
}

// handleQuotaRecalc returns the authoritative usage summed from the index
// aggregate (self-healing hdr-vsize). In the count model the index is always
// the source of truth, so this is a read; it exists for admin verification
// after migrations.
func (s *Server) handleQuotaRecalc(w http.ResponseWriter, r *http.Request) {
	var req quotaRecalcRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	uc, err := s.openUserContextSettled(req.User)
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
	folders, err := bundle.box.ListFolders()
	if err != nil {
		apiError(w, "recalc: list folders: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Force a rebuild of each folder's aggregate from records, then sum.
	names := mailbox.SelectableNames(folders)
	for _, name := range names {
		f, oerr := bundle.mbox.Folder(name, 0)
		if oerr != nil {
			continue
		}
		// Filled first: a rebuild sums the records, and a record that carries
		// no size would zero the folder on the operator's own command (#1728).
		if _, ferr := bundle.mbox.FillSizeless(f); ferr != nil {
			slog.Warn("quota recalc: sizes not filled", "user", req.User, "folder", name, "err", ferr)
		}
		if rerr := bundle.idx.RecomputeVSize(f.ID); rerr != nil {
			slog.Warn("quota recalc: rebuild failed", "user", req.User, "folder", name, "err", rerr)
		}
	}
	var limits quota.Limits
	if s.opts.AuthClient != nil {
		if pui, uerr := s.opts.AuthClient.Userdb(context.Background(), req.User); uerr == nil && pui != nil {
			limits = quota.ParseRules(pui.QuotaRules)
		}
	}
	// What the rebuilt aggregates hold, not the summary this recount drops.
	u := quota.CountUsageFromIndexes(bundle.mbox, names, limits)
	apiJSON(w, quotaRecalcResponse{
		User:         req.User,
		StorageBytes: u.StorageBytes,
		Messages:     u.Messages,
	})
}
