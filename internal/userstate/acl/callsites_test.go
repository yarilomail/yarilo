package acl_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Every ACL store the code builds either keeps the folders' key copies with
// its writes or never writes (MAILCRYPT §14.7; reviewer, 2026-12-06): a new
// site fails here until it is wired or named read-only with its reason.
func TestEveryACLStoreKeepsTheKeyCopiesOrOnlyReads(t *testing.T) {
	// The function a site is in, by file: wired when the function attaches
	// the copies; read-only when the store it builds is never written.
	wired := map[string]bool{
		"internal/imap/dispatch.go:openHandle":                     true,
		"internal/backendapi/acl.go:openACLStore":                  true,
		"internal/backendapi/folder_write.go:materialiseFolderACL": true,
		"internal/backendapi/folder_write.go:handleFolderDelete":   true,
		"internal/backendapi/folder_write.go:renameFolderACL":      true,
		"internal/backendapi/message_expunge.go:deleteIfEmpty":     true,
		"internal/jmap/store.go:open":                              true,
	}
	readOnly := map[string]string{
		"internal/imap/dispatch.go:openHandles":                 "compares list paths for the owner registry",
		"internal/lmtp/server.go:postAllowed":                   "reads the post right at delivery",
		"internal/storage/virtualsrc/virtualsrc.go:rightsOn":    "reads a virtual folder's source rights",
		"internal/storage/nsopen/nsopen.go:ACL":                 "the constructor the sites above call",
		"internal/storage/mailboxbuild/readers.go:shareReaders": "reads a folder's readers for the copies of its first key",
	}
	attaches := []string{"SetKeyShares", "withKeyShares", "wireCryptShares", "wireKeyShares"}
	writes := []string{"Set", "Update", "Remove", "Rename", "MaterialiseOnCreate"}

	root := filepath.Join("..", "..", "..")
	seen := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var builds bool
			calls := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch f := c.Fun.(type) {
				case *ast.SelectorExpr:
					calls[f.Sel.Name] = true
					if x, ok := f.X.(*ast.Ident); ok && ((x.Name == "acl" && f.Sel.Name == "New") || (x.Name == "nsopen" && f.Sel.Name == "ACL")) {
						builds = true
					}
				case *ast.Ident:
					calls[f.Name] = true
				}
				return true
			})
			if !builds {
				continue
			}
			site := rel + ":" + fn.Name.Name
			seen[site] = true
			switch {
			case wired[site]:
				if !anyOf(calls, attaches) {
					t.Errorf("%s builds an ACL store and no longer attaches the key copies", site)
				}
			case readOnly[site] != "":
				if rel != "internal/storage/nsopen/nsopen.go" && anyOf(calls, writes) {
					t.Errorf("%s is listed read-only (%s) and writes", site, readOnly[site])
				}
			default:
				t.Errorf("%s builds an ACL store: wire its key copies or list it read-only with the reason", site)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var gone []string
	for site := range wired {
		if !seen[site] {
			gone = append(gone, site)
		}
	}
	for site := range readOnly {
		if !seen[site] {
			gone = append(gone, site)
		}
	}
	sort.Strings(gone)
	for _, site := range gone {
		t.Errorf("%s is listed and builds no ACL store any more", site)
	}
}

func anyOf(calls map[string]bool, names []string) bool {
	for _, n := range names {
		if calls[n] {
			return true
		}
	}
	return false
}
