package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOnNFS(t *testing.T) {
	cases := []struct {
		name     string
		prefixes []string
		path     string
		want     bool
	}{
		{"none declared", nil, "/var/mail/nfs/u1", false},
		{"under a prefix", []string{"/srv", "/var/mail/nfs"}, "/var/mail/nfs/d/u1", true},
		{"the prefix itself", []string{"/var/mail/nfs/"}, "/var/mail/nfs", true},
		{"a name that only starts so", []string{"/var/mail/nfs"}, "/var/mail/nfs2/u1", false},
		{"above the prefix", []string{"/var/mail/nfs"}, "/var/mail", false},
		{"out of it by dots", []string{"/var/mail/nfs"}, "/var/mail/nfs/../local/u1", false},
		{"the root", []string{"/"}, "/home/u1", true},
		{"a name of dots inside", []string{"/var/mail"}, "/var/mail/..u1", true},
	}
	for _, c := range cases {
		if got := (&StorageConfig{NFSPaths: c.prefixes}).OnNFS(c.path); got != c.want {
			t.Errorf("%s: OnNFS(%q) = %v, want %v", c.name, c.path, got, c.want)
		}
	}
}

func TestLoadNFSPaths(t *testing.T) {
	cases := []struct {
		name, yaml, wantErr string
		want                int
	}{
		{"absent", "", "", 0},
		{"two paths", "storage:\n  nfs_paths: [/var/mail/nfs, /srv]\n", "", 2},
		{"a relative path", "storage:\n  nfs_paths: [var/mail]\n", "storage.nfs_paths", 0},
		{"an empty path", "storage:\n  nfs_paths: ['']\n", "storage.nfs_paths", 0},
		{"the removed key, nfs", "fts:\n  fts_storage_type: nfs\n", "storage.nfs_paths", 0},
		{"the removed key, local", "fts:\n  fts_storage_type: local\n", "storage.nfs_paths", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "yarilo.yaml")
			if err := os.WriteFile(path, []byte(c.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Load = %v, want an error that names %s", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := len(cfg.Storage.NFSPaths); got != c.want {
				t.Errorf("%d paths, want %d", got, c.want)
			}
		})
	}
}
