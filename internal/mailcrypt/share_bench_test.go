package mailcrypt

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
)

// A folder shared with n users under user_key: password: the key file's
// size, and the time to open the folder cold (key file read and the key
// unwrapped) as the owner and as the last grantee in the file (MAILCRYPT
// §14.7; reviewer, 2026-12-06).
func BenchmarkAFolderSharedWithManyUsers(b *testing.B) {
	for _, n := range []int{1, 100, 1000} {
		r := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password", PasswordDerivations: 2})
		root := b.TempDir()
		owner := FolderRef{User: "owner", Root: filepath.Join(root, "owner"), Dir: filepath.Join(root, "owner", "INBOX")}
		_ = os.MkdirAll(owner.Root, 0o700)
		ownerKey, err := r.Unlock(owner, []byte("pw"), true)
		if err != nil {
			b.Fatal(err)
		}
		owner.Key = ownerKey
		if err := r.EnsureFolderKey(owner); err != nil {
			b.Fatal(err)
		}
		var gs []Grantee
		keys := map[string]FolderRef{}
		for i := range n {
			g := Grantee{ID: fmt.Sprintf("user%04d", i), Root: filepath.Join(root, fmt.Sprintf("user%04d", i))}
			_ = os.MkdirAll(g.Root, 0o700)
			// The public half is all a grant needs; the private half, wrapped
			// by the password, only for the reader measured below.
			id, pub, err := keyfile.NewIdentity(keyfile.X25519)
			if err != nil {
				b.Fatal(err)
			}
			if err := keyfile.WriteUser(g.Root, &keyfile.User{Active: pub, Keys: []keyfile.UserKey{{Protection: "password", Public: pub}}}); err != nil {
				b.Fatal(err)
			}
			keys[g.ID] = FolderRef{User: g.ID, Root: g.Root, Key: id}
			gs = append(gs, g)
		}
		start := time.Now()
		if err := r.SyncShares(owner, gs, nil); err != nil {
			b.Fatal(err)
		}
		grant := time.Since(start)
		st, _ := os.Stat(filepath.Join(owner.Dir, keyfile.FolderFile))
		b.Logf("n=%d: key file %d bytes, copies for all made in %v", n, st.Size(), grant.Round(time.Millisecond))
		last := keys[gs[n-1].ID]
		lastKey := last.Key
		reader := FolderRef{User: "owner", Root: owner.Root, Dir: owner.Dir,
			Accessor: &Accessor{User: last.User, Root: last.Root, Key: func() age.Identity { return lastKey }}}
		for _, tc := range []struct {
			name string
			ref  FolderRef
		}{{"owner", owner}, {"grantee", reader}} {
			b.Run(fmt.Sprintf("n=%d/%s", n, tc.name), func(b *testing.B) {
				for b.Loop() {
					cold := NewRing(RingOptions{KeyType: keyfile.X25519, UserKey: "password"})
					f, err := cold.folder(tc.ref.Dir)
					if err != nil {
						b.Fatal(err)
					}
					if _, _, err := cold.folderIdentities(tc.ref, f); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
