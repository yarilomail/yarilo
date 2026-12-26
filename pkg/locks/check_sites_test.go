package locks_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checkedStep is a function that makes a write under a lock visible: it calls
// locks.Check before the call that shows it (#2835).
type checkedStep struct {
	file, fn, visible string
}

// The steps that make a write under a lock visible: a file's rename or
// removal, a directory's create, rename or removal, a journal or map commit, a
// body written into a shared storage file, a cache field.
var checkedSteps = []checkedStep{
	{"internal/jmap/identity.go", "Server.withIdentities", "os.Rename"},
	{"internal/jmap/submission.go", "Server.withRecords", "os.Rename"},
	{"internal/jmap/upload.go", "uploadStore.put", "os.Rename"},
	{"internal/mailcrypt/keyfile/keyfile.go", "writeJSON", "os.Rename"},
	{"internal/msgcache/envelope.go", "Handle.storeField", ""},
	{"internal/storage/index/file/cache_expunge.go", "userIndex.cacheExpunged", "cf.ExpungeCount"},
	{"internal/sieve/dupfile.go", "FileDuplicateTracker.writeRecords", "os.Rename"},
	{"internal/sieve/index.go", "fsIndex.update", "os.Rename"},
	{"internal/sieve/scripts.go", "FsScriptStore.Deactivate", "os.Remove"},
	{"internal/sieve/scripts.go", "FsScriptStore.InitUser", "os.WriteFile"},
	{"internal/sieve/scripts.go", "FsScriptStore.SaveScript", "os.Rename"},
	{"internal/sieve/scripts.go", "FsScriptStore.SetActive", "os.Rename"},
	{"internal/sieve/sendlimit.go", "sendLimit.incrFile", "os.Rename"},
	{"internal/sieve/storage.go", "writeVacationRecords", "os.Rename"},
	{"internal/storage/foldercounts/foldercounts.go", "Drop", "os.Remove"},
	{"internal/storage/foldercounts/foldercounts.go", "Update", "os.Rename"},
	{"internal/storage/index/file/folder.go", "folderState.appendMutLog", "os.OpenFile"},
	{"internal/storage/index/file/folder.go", "truncateLogLineage", "os.Rename"},
	{"internal/storage/index/file/folder.go", "userIndex.PurgeCache", "os.Rename"},
	{"internal/storage/mailbox/dboxv2/rewrite.go", "userMailbox.RewriteRecord", "os.Rename"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.AssignUID", "os.Rename"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.Copy", "os.Link"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.DiscardSaved", "os.Remove"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.Move", "os.Rename"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.RestoreMoved", "os.Rename"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.createOnDisk", "os.MkdirAll"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.deleteOnDiskHeld", "mailbox.RemoveDboxFolder"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.ensureUIDValidity", "os.Link"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.ensureUIDValidity", "os.Rename"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.removeLocked", "os.Remove"},
	{"internal/storage/mailbox/dboxv2/sdbox.go", "userMailbox.renameOnDisk", "os.Rename"},
	{"internal/storage/mailbox/maildir/rewrite.go", "userMailbox.swapHeld", "os.Rename"},
	{"internal/storage/mailbox/mdbox/mdbox.go", "userMailbox.createOnDisk", "os.MkdirAll"},
	{"internal/storage/mailbox/mdbox/mdbox.go", "userMailbox.deleteOnDiskHeld", "mailbox.RemoveDboxFolder"},
	{"internal/storage/mailbox/mdbox/mdbox.go", "userMailbox.placeSized", "f.WriteAt"},
	{"internal/storage/mailbox/mdbox/split.go", "userMailbox.writeSplitJournal", "os.Rename"},
	{"internal/storage/mailbox/mdbox/mdbox.go", "userMailbox.renameOnDisk", "os.Rename"},
	{"internal/storage/mailbox/mdbox/mdboxmap/log.go", "Map.writeLogTxLocked", "m.openLogLocked"},
	{"internal/storage/mailbox/mdbox/mdboxmap/map.go", "Map.writeBaseLocked", "os.Rename"},
	{"internal/userstate/acl/acl.go", "Store.Remove", "os.Remove"},
	{"internal/userstate/acl/acl.go", "Store.Rename", "os.Rename"},
	{"internal/userstate/acl/acl.go", "Store.writeAtomicLocked", "os.Rename"},
	{"internal/userstate/acl/acllist.go", "Store.writeListAtomicLocked", "os.Rename"},
	{"internal/userstate/folders/folders.go", "Store.append", "os.OpenFile"},
	{"internal/userstate/folders/folders.go", "Store.foldIfLong", "os.Rename"},
	{"internal/userstate/specialuse/specialuse.go", "Store.writeAtomic", "os.Rename"},
	{"internal/userstate/subs/subs.go", "Store.writeAtomic", "os.Rename"},
	{"internal/userstate/threads/store.go", "swapTail", "os.Rename"},
	{"internal/userstate/threads/threads.go", "Append", "os.OpenFile"},
	{"internal/userstate/threads/threads.go", "Compact", "os.Rename"},
	{"internal/userstate/uidvalidity/uidvalidity.go", "Allocator.read", "os.Rename"},
	{"internal/userstate/uidvalidity/uidvalidity.go", "Allocator.write", "os.Rename"},
	{"internal/backendapi/welcome.go", "Server.saveWelcome", "ops.Save"},
	{"internal/welcome/welcome.go", "Send", ""},
	{"internal/welcome/welcome.go", "write", "tx.Commit"},
}

// Packages that take a lock and write through another package's checked
// step, not one of their own.
var writesThrough = map[string]string{
	"internal/backendapi":                     "the index journal, the drivers' rewrites",
	"internal/storage/mailbox/virtual":        "the index journal",
	"internal/storage/mailops":                "key files, thread log, folder count summary",
	"internal/storage/mailboxbuild":           "key files, rewritten by the crypt layer",
	"internal/storage/mailbox/mdbox":          "listed",
	"internal/storage/index/file":             "listed",
	"internal/storage/mailbox/dboxv2":         "listed",
	"internal/storage/mailbox/mdbox/mdboxmap": "listed",
}

// Every step that makes a write under a lock visible checks the lock first,
// and every package that takes a lock has its steps listed (#2835).
func TestEveryLockedWriteChecksItsLockFirst(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	listed := map[string]bool{}
	for _, st := range checkedSteps {
		listed[filepath.Dir(st.file)] = true
		f, err := parser.ParseFile(fset, filepath.Join(root, st.file), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		fd := findFunc(f, st.fn)
		if fd == nil {
			t.Errorf("%s: %s not found", st.file, st.fn)
			continue
		}
		check, visible := token.NoPos, token.NoPos
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := callName(call)
			if (name == "locks.Check" || name == "hold.Check") && check == token.NoPos {
				check = call.Pos()
			}
			if st.visible != "" && name == st.visible && visible == token.NoPos {
				visible = call.Pos()
			}
			return true
		})
		switch {
		case check == token.NoPos:
			t.Errorf("%s %s: makes a write visible without locks.Check", st.file, st.fn)
		case st.visible != "" && visible == token.NoPos:
			t.Errorf("%s %s: no %s: the list is stale", st.file, st.fn, st.visible)
		case st.visible != "" && visible < check && !cleanupOnly(fd, st.visible, check):
			t.Errorf("%s %s: %s before locks.Check", st.file, st.fn, st.visible)
		}
	}
	// Every package that takes a lock is listed, or names whose step it
	// writes through.
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, take := range []string{"locks.Hold(", "locks.Take(", "locks.TakeShared(", "locks.WithLock"} {
			if strings.Contains(string(src), take) {
				rel, _ := filepath.Rel(root, filepath.Dir(path))
				if !listed[rel] && writesThrough[rel] == "" {
					t.Errorf("%s takes a lock and none of its writes is listed in checkedSteps", rel)
				}
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func findFunc(f *ast.File, name string) *ast.FuncDecl {
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		got := fd.Name.Name
		if fd.Recv != nil {
			t := fd.Recv.List[0].Type
			if st, ok := t.(*ast.StarExpr); ok {
				t = st.X
			}
			if id, ok := t.(*ast.Ident); ok {
				got = id.Name + "." + got
			}
		}
		if got == name {
			return fd
		}
	}
	return nil
}

func callName(call *ast.CallExpr) string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	switch x := sel.X.(type) {
	case *ast.Ident:
		return x.Name + "." + sel.Sel.Name
	case *ast.SelectorExpr:
		// fc.hold.Check: a hold's own check, by its field.
		return x.Sel.Name + "." + sel.Sel.Name
	}
	return ""
}

// cleanupOnly reports whether every call to visible before the check is a
// cleanup of a temporary, not the step itself: os.Remove of a temp name.
func cleanupOnly(fd *ast.FuncDecl, visible string, check token.Pos) bool {
	ok := true
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		call, is := n.(*ast.CallExpr)
		if !is || call.Pos() >= check || callName(call) != visible {
			return true
		}
		arg := ""
		if len(call.Args) > 0 {
			if id, is := call.Args[0].(*ast.Ident); is {
				arg = id.Name
			}
		}
		if !strings.Contains(strings.ToLower(arg), "tmp") {
			ok = false
		}
		return true
	})
	return ok
}
