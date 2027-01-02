package mailbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
)

// TrashDir is the directory under a store's or an index's root that a deleted
// folder is renamed into before its files go (#3152). It is never listed.
const TrashDir = "yarilo-trash"

// removeTree is os.RemoveAll. Test seam.
var removeTree = os.RemoveAll

// SetRemoveTreeForTest replaces the removal of a trash entry; the returned
// function puts it back. Tests only.
func SetRemoveTreeForTest(f func(string) error) func() {
	old := removeTree
	removeTree = f
	return func() { removeTree = old }
}

// renameTree is os.Rename. Test seam.
var renameTree = os.Rename

// SetRenameTreeForTest replaces the rename into the trash; the returned
// function puts it back. Tests only.
func SetRenameTreeForTest(f func(from, to string) error) func() {
	old := renameTree
	renameTree = f
	return func() { renameTree = old }
}

// MoveToTrash renames path into root's trash; the rename is the delete. A
// path that is not there is no error.
func MoveToTrash(root, path string) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	trash := filepath.Join(root, TrashDir)
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return fmt.Errorf("mailbox/trash: %w", err)
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	err := renameTree(path, filepath.Join(trash, hex.EncodeToString(id[:])))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, syscall.EXDEV):
		err = removeTree(path)
	}
	if err != nil {
		return fmt.Errorf("mailbox/trash: %w", err)
	}
	return nil
}

// EmptyTrash removes what root's trash holds, best effort: on NFS an entry
// whose file is still open elsewhere stays for the next delete. The directory
// itself stays, so a rename into it cannot race its removal.
func EmptyTrash(root string) {
	trash := filepath.Join(root, TrashDir)
	entries, err := os.ReadDir(trash)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("mailbox: trash not read", "dir", trash, "err", err)
		}
		return
	}
	for _, e := range entries {
		err := removeTree(filepath.Join(trash, e.Name()))
		switch {
		case err == nil:
		case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.EEXIST), errors.Is(err, syscall.EBUSY):
			slog.Debug("mailbox: trash entry still open elsewhere, left for the next delete", "dir", trash, "entry", e.Name())
		default:
			slog.Warn("mailbox: trash entry not removed", "dir", trash, "entry", e.Name(), "err", err)
		}
	}
}
