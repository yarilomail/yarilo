package mailbox

import (
	"cmp"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
)

// RemoveDboxFolder deletes the folder whose directory is dir in a store that
// nests a child's directory inside its parent's: what is the folder's own goes
// through the trash beside root, its children stay and the name lists as
// \Noselect (RFC 3501 6.3.4, #2929), and a directory left empty goes.
func RemoveDboxFolder(root, dir string, isMarkerDir func(name string) bool) error {
	trashRoot := filepath.Dir(filepath.Clean(root))
	defer EmptyTrash(trashRoot)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	// The marker first: without it the name is no folder, whatever follows.
	slices.SortStableFunc(entries, func(a, b os.DirEntry) int {
		return cmp.Compare(rank(isMarkerDir(a.Name())), rank(isMarkerDir(b.Name())))
	})
	gone := false
	for _, e := range entries {
		if e.IsDir() && !isMarkerDir(e.Name()) && e.Name() != FTSIndexDir {
			continue
		}
		err := MoveToTrash(trashRoot, filepath.Join(dir, e.Name()))
		switch {
		case err == nil:
			gone = gone || isMarkerDir(e.Name())
		case gone:
			slog.Warn("mailbox: left beside a deleted folder", "dir", dir, "entry", e.Name(), "err", err)
		default:
			return err
		}
	}
	pruneEmptyParents(root, dir)
	return nil
}

// IsDboxMarkerDir reports the directory that makes a dbox folder selectable.
func IsDboxMarkerDir(name string) bool { return name == dboxMailsSubdir }

func rank(first bool) int {
	if first {
		return 0
	}
	return 1
}

// pruneEmptyParents removes dir and each directory above it, up to root and
// not root itself, while it is empty: the names a deleted parent kept for
// its children, once the last child is gone.
func pruneEmptyParents(root, dir string) {
	root = filepath.Clean(root)
	for dir = filepath.Clean(dir); dir != root && len(dir) > len(root); dir = filepath.Dir(dir) {
		rel, err := filepath.Rel(root, dir)
		if err != nil || rel == "." || rel == ".." || filepath.IsAbs(rel) || len(rel) >= 2 && rel[:2] == ".." {
			return
		}
		if os.Remove(dir) != nil {
			// Not empty, or gone: either way nothing above it is ours.
			return
		}
	}
}

// HierarchySeparated is a store that says which separator its folder names
// use, so a rename can find a folder's children.
type HierarchySeparated interface {
	HierarchySeparator() string
}
