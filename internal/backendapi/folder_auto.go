package backendapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/mailboxcreate"
	"github.com/yarilomail/yarilo/v2/internal/userstate/subs"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// openFolder answers whether name is there to write into, making it first
// when the namespace's configuration says every user has it: INBOX, or a
// mailbox set to auto = create or subscribe, subscribed for subscribe. That
// is what a session's open does, and what the reference's open does for a
// write. Any other missing folder stays missing. The code is the HTTP status
// of an error.
func (s *Server) openFolder(ctx context.Context, uc *userContext, b *nsBundle, user, name string) (bool, int, error) {
	if name == "INBOX" {
		code, err := s.createStructure(ctx, uc, b, user)
		if err != nil && code != http.StatusConflict {
			return false, code, err
		}
		return true, http.StatusOK, nil
	}
	if err := mailbox.CheckName(b.box, name); err != nil {
		return false, http.StatusBadRequest, err
	}
	// The tree is made only for a folder that is to be made: a missing one
	// that is not configured writes nothing.
	if mb, ok := b.spec.AutoMailboxes()[name]; ok && (mb.Auto == mailbox.AutoCreate || mb.Auto == mailbox.AutoSubscribe) {
		if err := b.materialise(); err != nil {
			return false, http.StatusInternalServerError, err
		}
		// A configured mailbox that could not be made says why: the mailbox
		// count limit, say, and not a folder that is not there.
		if _, err := mailboxcreate.OneErr(s.autoTarget(uc, b), b.spec.AutoMailboxes(), name); err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, mailboxcreate.ErrLimit) {
				code = http.StatusInsufficientStorage
			}
			return false, code, fmt.Errorf("make the configured mailbox %s: %w", name, err)
		}
	}
	ok, err := b.box.FolderExists(name)
	if err != nil {
		return false, http.StatusServiceUnavailable, err
	}
	return ok, http.StatusOK, nil
}

// autoTarget is the session's creation of a configured mailbox for this
// namespace: the folder in store and index, its ACL, the list event, and the
// subscription.
func (s *Server) autoTarget(uc *userContext, b *nsBundle) mailboxcreate.Target {
	return mailboxcreate.Target{
		Store: b.box, Box: b.mbox, Limit: s.opts.Save.Quota.Policy.MailboxCount,
		Created: func(rel string) {
			if err := s.materialiseFolderACL(b, rel); err != nil {
				slog.Warn("backendapi: configured mailbox left without its acl", "user", b.info.Username, "folder", rel, "err", err)
			}
			s.writeOps(b).EmitList(locks.EventMailboxCreate, b.spec.Prefix+rel)
		},
		Subscribe: func(rel string) error {
			st, key := s.subscriptions(uc, b, rel)
			if st == nil {
				return nil
			}
			_, err := st.AddOwn(key)
			return err
		},
	}
}

// subscriptions is the file that keeps name's subscription in b's namespace,
// its own or the personal namespace's under its prefix, and name's row in it;
// nil when the personal namespace is not open.
func (s *Server) subscriptions(uc *userContext, b *nsBundle, name string) (*subs.Store, string) {
	key := name
	if !b.spec.KeepsSubscriptions() {
		personal, ok := uc.handles["personal"]
		if !ok || personal == nil {
			return nil, ""
		}
		prefix := b.spec.Prefix
		if mailbox.PrefixIsOwnerTemplated(prefix) {
			prefix = strings.Replace(prefix, mailbox.OwnerVar, b.info.Username, 1)
		}
		key, b = prefix+name, personal
	}
	return subs.New(b.folderControlRoot(), subsFileFor(b.spec), uc.info.Username, uc.lockOwner(), s.opts.Locker), key
}
