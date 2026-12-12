package mailboxbuild

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Every process that writes mail tells the crypt layer where a folder's
// readers come from, so a first key made by any writer, a delivery included,
// carries the copies under user_key: password (MAILCRYPT §14.7; reviewer,
// 2026-12-06). A process that builds stores and does not is listed with why.
func TestEveryWriterSetsTheShareReaders(t *testing.T) {
	noWrites := map[string]string{
		"app/yarilo-quota-status": "opens stores without keys and reads sizes",
	}
	root := filepath.Join("..", "..", "..")
	pkgs := map[string][]string{}
	for _, dir := range []string{"app", "internal/backend"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			pkgs[filepath.ToSlash(rel)] = append(pkgs[filepath.ToSlash(rel)], string(b))
			return nil
		})
	}
	var builds int
	for pkg, files := range pkgs {
		all := strings.Join(files, "\n")
		if !strings.Contains(all, "mailboxbuild.ByDriver(") && !strings.Contains(all, "mailboxbuild.CryptLayer(") &&
			!strings.Contains(all, "mailboxbuild.SetMetadataDict(") {
			continue
		}
		builds++
		sets := strings.Contains(all, "mailboxbuild.SetShareReaders(")
		switch why, listed := noWrites[pkg]; {
		case listed && sets:
			t.Errorf("%s is listed as not writing (%s) and sets the readers", pkg, why)
		case !listed && !sets:
			t.Errorf("%s builds mail stores and never calls SetShareReaders: its first keys would carry no copies", pkg)
		}
	}
	if builds < 4 {
		t.Fatalf("found %d processes building mail stores, which cannot be right", builds)
	}
}

// A process that never set the readers refuses a first key under password
// instead of making it without copies; once set, the readers are those of
// the ACL that decides the right, inherited and global included.
func TestShareReadersComeFromTheDecidingACL(t *testing.T) {
	readersMu.Lock()
	saved := readersACL
	readersACL = nil
	readersMu.Unlock()
	t.Cleanup(func() { readersMu.Lock(); readersACL = saved; readersMu.Unlock() })

	home := t.TempDir()
	ref := mailcrypt.FolderRef{User: "alice", Folder: "Team/Sub",
		ACL: mailcrypt.ACLPlace{Home: home, Driver: "maildir", Separator: "/"}}
	if _, err := shareReaders(ref); !errors.Is(err, errNoReaders) {
		t.Fatalf("without SetShareReaders: %v", err)
	}
	if err := SetShareReaders(config.ACLConfig{Enabled: true, Global: []config.GlobalACLRule{
		{Mailbox: "*", Entries: []config.GlobalACLEntry{{Identifier: "user=carol", Rights: "lr"}}},
	}}, func(u string) string { return "/roots/" + u }); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".Team"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".Team", "yarilo-acl"), []byte("user=bob lr\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gs, err := shareReaders(ref)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range gs {
		ids = append(ids, g.ID+"@"+g.Root)
	}
	if want := []string{"bob@/roots/bob", "carol@/roots/carol"}; !slices.Equal(ids, want) {
		t.Fatalf("readers %v, want %v", ids, want)
	}
}
