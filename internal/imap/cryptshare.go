package imap

import (
	"context"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/nsopen"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// wireCryptShares ties h's folders' key copies to its ACL writes under
// user_key: password, and marks another user's store as read by the session
// user, whose own copies then open it (MAILCRYPT §14.7). A public namespace's
// store has no copies: its keys are the store's.
func (s *session) wireCryptShares(h *nsHandle, ui *mailbox.UserInfo, me *mailbox.UserInfo) {
	if h.acl == nil || h.mbox == nil || mailbox.IsSharedByAll(ui.LockUser()) {
		return
	}
	if ks := mailops.New(s.mailopsConfig(), h.mbox, ui).KeyShares(h.mbox, s.cryptRoot); ks != nil {
		h.acl.SetKeyShares(ks)
	}
	if me == nil {
		return
	}
	own := func() mailbox.UserMailbox {
		if s.primary == nil || s.primary.box == nil {
			return nil
		}
		return mailbox.Driver(s.primary.box)
	}
	if ui.Username == me.Username {
		// Another namespace over the user's own store: the session's key.
		if k, ok := mailbox.Driver(h.box).(interface{ SetCryptOwnKey(func() age.Identity) }); ok {
			k.SetCryptOwnKey(func() age.Identity {
				if p, ok := own().(interface{ CryptUserKey() age.Identity }); ok && p != nil {
					return p.CryptUserKey()
				}
				return nil
			})
		}
		return
	}
	if a, ok := mailbox.Driver(h.box).(interface{ SetCryptAccessor(*mailcrypt.Accessor) }); ok {
		a.SetCryptAccessor(cryptAccessor(me, s.cryptRoot(me.Username), own))
	}
}

// cryptAccessor is me reading another user's store: their copies open with
// the key their own store's handle holds.
func cryptAccessor(me *mailbox.UserInfo, root string, own func() mailbox.UserMailbox) *mailcrypt.Accessor {
	return &mailcrypt.Accessor{User: me.Username, Root: root, Key: func() age.Identity {
		if k, ok := own().(interface{ CryptUserKey() age.Identity }); ok {
			return k.CryptUserKey()
		}
		return nil
	}}
}

// cryptRoot is user's own store root, where their user key lives.
func (s *session) cryptRoot(user string) string {
	if s.srv.opts.UserdbLookup == nil {
		return ""
	}
	ui, err := s.srv.opts.UserdbLookup(context.Background(), user)
	if err != nil || ui == nil {
		return ""
	}
	for _, spec := range s.srv.opts.Namespaces {
		if spec.Type == NamespacePersonal {
			return nsopen.StoreRoot(s.mailboxBackendFor(spec, ui), ui)
		}
	}
	return ""
}
