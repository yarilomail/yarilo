package mailops

import (
	"slices"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// shareKeys is a store whose folders' key copies follow their ACL.
type shareKeys interface {
	SyncKeyShares(folder string, grantees []mailcrypt.Grantee, require map[string]bool) error
	SharesDecideAccess() bool
}

// RootFunc names a user's store root, where their key file lives; "" for a
// user the deployment does not know.
type RootFunc func(user string) string

// KeyShares keeps box's folders' key copies in step with their ACL writes
// (the acl package's KeyShares, MAILCRYPT §14.7): every step under the
// owner's thread lock, the one a folder's first key is made under. nil when
// copies decide nothing: no folder keys, or a user_key other than password.
func (o *Ops) KeyShares(box mailbox.Box, roots RootFunc) *KeyShares {
	c, ok := mailbox.Driver(box.Store()).(shareKeys)
	if !ok || !c.SharesDecideAccess() {
		return nil
	}
	return &KeyShares{o: o, box: box, keys: c, roots: roots}
}

// KeyShares is Ops.KeyShares.
type KeyShares struct {
	o     *Ops
	box   mailbox.Box
	keys  shareKeys
	roots RootFunc
}

// Hold runs fn under the owner's thread lock.
func (k *KeyShares) Hold(_ string, fn func() error) error { return k.o.underKeyLock(k.box, fn) }

// Sync makes folder's copies match readers.
func (k *KeyShares) Sync(folder string, readers, require, renew []string) error {
	req := make(map[string]bool, len(require))
	for _, r := range require {
		req[r] = true
	}
	gs := Grantees(readers, k.roots)
	for i := range gs {
		gs[i].Renew = slices.Contains(renew, gs[i].ID)
	}
	return k.keys.SyncKeyShares(folder, gs, req)
}

// Folders are the store's folders.
func (k *KeyShares) Folders() ([]string, error) {
	fs, err := k.box.Store().ListFolders()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Name)
	}
	return out, nil
}

// Grantees are readers with their store roots.
func Grantees(readers []string, roots RootFunc) []mailcrypt.Grantee {
	out := make([]mailcrypt.Grantee, 0, len(readers))
	for _, r := range readers {
		g := mailcrypt.Grantee{ID: r}
		if mailcrypt.GranteeKind(r) == mailcrypt.KindUser && roots != nil {
			g.Root = roots(r)
		}
		out = append(out, g)
	}
	return out
}
