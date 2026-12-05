package mailboxbuild

import (
	"context"
	"errors"
	"sync"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/nsopen"
	"github.com/yarilomail/yarilo/v2/internal/userstate/acl"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// The folder readers the crypt layer makes a first key's copies for, under
// user_key: password (MAILCRYPT §14.7): one source per process, so every
// writer, a delivery included, makes them.
var (
	readersMu  sync.RWMutex
	readersACL *config.ACLConfig
	readersGl  *acl.Global
	roots      mailops.RootFunc
)

// SetShareReaders gives the crypt layer the ACL settings and a way to find a
// user's store root. Every process that writes mail calls it with the store
// built; under password a first key made without it is refused.
func SetShareReaders(cfg config.ACLConfig, rootOf mailops.RootFunc) error {
	g, err := acl.NewGlobal(cfg.Global)
	if err != nil {
		return err
	}
	readersMu.Lock()
	defer readersMu.Unlock()
	readersACL, readersGl, roots = &cfg, g, rootOf
	return nil
}

var errNoReaders = errors.New("storage.mail_crypt: this process lists no folder readers, so a folder's first key would carry no copies under user_key: password")

// shareReaders lists ref's readers by the ACL that decides the read right,
// read from the files, without the cache and the ACL lock: the caller holds
// the owner's thread lock.
func shareReaders(ref mailcrypt.FolderRef) ([]mailcrypt.Grantee, error) {
	readersMu.RLock()
	cfg, g, rootOf := readersACL, readersGl, roots
	readersMu.RUnlock()
	if cfg == nil {
		return nil, errNoReaders
	}
	if !cfg.Enabled {
		return nil, nil
	}
	p := ref.ACL
	st := acl.New(p.Home, p.MailPath, p.Driver, p.Separator, p.EscapeChar, ref.User, "", acl.Policy{
		DefaultsFromInbox: cfg.DefaultsFromInbox,
		GlobalsOnly:       cfg.GlobalsOnly,
		Global:            g,
	}, nil)
	rs, err := st.ReadersOf(ref.Folder, mailbox.SepOrDefault(p.Separator)[0])
	if err != nil {
		return nil, err
	}
	return mailops.Grantees(rs, rootOf), nil
}

// RootsVia finds a user's store root through the userdb lookup and the
// store's backend; "" for a user it does not know, or without a lookup.
func RootsVia(lookup func(context.Context, string) (*mailbox.UserInfo, error), mb mailbox.MailboxBackend) mailops.RootFunc {
	return func(user string) string {
		if lookup == nil {
			return ""
		}
		ui, err := lookup(context.Background(), user)
		if err != nil || ui == nil {
			return ""
		}
		return nsopen.StoreRoot(mb, ui)
	}
}
