package backendapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/nsopen"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// withKeyShares ties store's writes to the key copies of bundle's folders
// (MAILCRYPT §14.7). A public namespace's store has none.
func (s *Server) withKeyShares(store *acl.Store, bundle *nsBundle) *acl.Store {
	if bundle == nil || bundle.mbox == nil || mailbox.IsSharedByAll(bundle.info.LockUser()) {
		return store
	}
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, bundle.mbox, bundle.info)
	if ks := ops.KeyShares(bundle.mbox, s.CryptRoot); ks != nil {
		store.SetKeyShares(ks)
	}
	return store
}

// CryptRoot is user's own store root, where their user key lives; "" for a
// user the userdb does not know.
func (s *Server) CryptRoot(user string) string {
	uc, err := s.openUserContextReadOnly(user)
	if err != nil {
		return ""
	}
	defer uc.Close()
	for _, ns := range s.opts.Namespaces {
		if strings.EqualFold(strings.TrimSpace(ns.Type), "personal") {
			return nsopen.StoreRoot(s.mailboxBackendFor(ns, uc.info), uc.info)
		}
	}
	return nsopen.StoreRoot(s.opts.Mailbox, uc.info)
}

// aclWriteError answers an ACL write the key copies stopped, the ACL left as
// it was: 409 naming why. Under user_key: password this API holds no key,
// so it cannot share at all (reviewer, 2026-12-06).
func aclWriteError(w http.ResponseWriter, what string, err error) {
	var refused *mailcrypt.ShareRefusedError
	switch {
	case errors.As(err, &refused):
		apiError(w, strings.TrimPrefix(refused.Error(), "mailcrypt: "), http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrUserKeyLocked):
		apiError(w, "under user_key: password the backend API holds no user key and cannot change who reads a folder: the owner grants it over IMAP or JMAP", http.StatusConflict)
	case errors.Is(err, mailcrypt.ErrNoShareCopy):
		apiError(w, strings.TrimPrefix(err.Error(), "mailcrypt: "), http.StatusConflict)
	default:
		apiError(w, what+": "+err.Error(), http.StatusInternalServerError)
	}
}

// walkShares is crypt shares sync for one user: each folder of the personal
// namespace, under the owner's thread lock, gets a copy of its keys for every
// named reader with a mail key, and the readers who cannot have one are
// listed (MAILCRYPT §14.7, §14.8). Public folders have no copies.
func (s *Server) walkShares(ctx context.Context, job *cryptJob, req cryptRequest, uc *userContext) error {
	b, err := uc.ns(s, "")
	if err != nil {
		return err
	}
	if b == nil {
		return errNoMailHome
	}
	ring := s.opts.Crypt.KeyRing()
	ops := mailops.New(mailops.Config{Protocol: "backend-api", Locker: s.opts.Locker}, b.mbox, b.info)
	entries, err := b.box.ListFolders()
	if err != nil {
		return fmt.Errorf("shares sync: list folders: %w", err)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.Selectable {
			continue
		}
		ref, ok := cryptRefOf(b, e.Name)
		if !ok {
			return errors.New("shares sync: the store keeps no folder keys")
		}
		var losses []mailcrypt.ShareLoss
		err := ops.HoldKeys(b.mbox)(func() error {
			var err error
			losses, err = ring.SyncSharesForMove(ref)
			return err
		})
		job.mu.Lock()
		job.Seen++
		if err != nil {
			job.FoldersFailed++
			job.Folders = append(job.Folders, &cryptFolder{Namespace: "personal", Folder: e.Name, Error: err.Error()})
		} else {
			job.Synced++
			for _, l := range losses {
				job.Losing = append(job.Losing, cryptShareLoss{Namespace: "personal", Folder: e.Name, ShareLoss: l})
				mailcrypt.CountShareLoss(l.Kind)
			}
		}
		job.mu.Unlock()
		if err != nil {
			slog.Warn("backendapi/crypt: shares sync left a folder", "user", req.User, "folder", e.Name, "err", err)
		}
	}
	return nil
}
