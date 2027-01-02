package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

// OnNFS reports whether path is under one of storage.nfs_paths, compared by
// whole path segments.
func (c *StorageConfig) OnNFS(path string) bool {
	path = filepath.Clean(path)
	for _, prefix := range c.NFSPaths {
		rel, err := filepath.Rel(filepath.Clean(prefix), path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}

func validateNFSPaths(paths []string) error {
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("config: storage.nfs_paths: %q is not an absolute path", p)
		}
	}
	return nil
}
