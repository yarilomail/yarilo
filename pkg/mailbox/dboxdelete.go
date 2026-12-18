package mailbox

import (
	"os"
	"path/filepath"
)

// RemoveDboxFolder deletes the folder whose directory is dir in a store that
// nests a child folder's directory inside its parent's (sdbox, mdbox): a
// folder with children keeps its directory, without the marker that made it
// selectable, so the children stay where they are and the name lists as
// \Noselect (RFC 3501 6.3.4, #2929). A folder without children goes whole,
// and so does each parent above it left with nothing in it.
func RemoveDboxFolder(root, dir string, isMarkerDir func(name string) bool) error {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	child := func(e os.DirEntry) bool {
		return e.IsDir() && !isMarkerDir(e.Name()) && e.Name() != FTSIndexDir
	}
	if !slicesContainsFunc(entries, child) {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		pruneEmptyParents(root, filepath.Dir(dir))
		return nil
	}
	for _, e := range entries {
		if child(e) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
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

func slicesContainsFunc(entries []os.DirEntry, f func(os.DirEntry) bool) bool {
	for _, e := range entries {
		if f(e) {
			return true
		}
	}
	return false
}

// HierarchySeparated is a store that says which separator its folder names
// use, so a rename can find a folder's children.
type HierarchySeparated interface {
	HierarchySeparator() string
}
