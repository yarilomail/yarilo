package ftsstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// Whether the directory fsync is issued follows the index directory: one under
// storage.nfs_paths skips it, any other pays for it.
func TestNFSPathDecidesDirSync(t *testing.T) {
	onNFS := func(dir string) bool { return strings.HasPrefix(dir, "/nfs/") }
	cases := []struct {
		name  string
		onNFS func(string) bool
		dir   string
		want  bool
	}{
		{"no paths declared", nil, "/nfs/u1/fts", true},
		{"index on a local disk", onNFS, "/local/u1/fts", true},
		{"index on nfs", onNFS, "/nfs/u1/fts", false},
	}
	for _, c := range cases {
		if got := NewPosix(fts.Layout{}, c.onNFS).dirSyncUseful(c.dir); got != c.want {
			t.Errorf("%s: dirSyncUseful(%q) = %v, want %v", c.name, c.dir, got, c.want)
		}
	}
}

// Sync must still answer for a directory that cannot be opened on a medium
// where the call is skipped: the skip is the answer, not a deferred failure.
func TestSyncOnNFSDoesNotTouchTheDirectory(t *testing.T) {
	p := NewPosix(fts.Layout{}, func(string) bool { return true })
	if err := p.Sync(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Errorf("Sync on nfs = %v, want nil", err)
	}
	local := NewPosix(fts.Layout{}, nil)
	if err := local.Sync(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("Sync on local reported success for a directory that does not exist")
	}
}

// The driver in fts_index_root selects the implementation. An unknown one is
// refused at startup, because a name with nothing behind it would otherwise be
// treated as a path and write the index into a directory named after the
// driver.
func TestDriverSelection(t *testing.T) {
	tests := []struct {
		name       string
		root       string
		wantDriver string
		wantRest   string
		wantErr    bool
	}{
		{"reference form", "posix:prefix=/srv/fts/%d/%n", "posix", "/srv/fts/%d/%n", false},
		{"location form", "posix:/srv/fts", "posix", "/srv/fts", false},
		{"bare path is posix", "/srv/fts", "posix", "/srv/fts", false},
		{"case is not part of the name", "POSIX:prefix=/srv/fts", "posix", "/srv/fts", false},
		{"unknown driver is refused", "s3:bucket=mail-fts", "s3", "bucket=mail-fts", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			driver, rest := DriverOf(tc.root)
			if driver != tc.wantDriver || rest != tc.wantRest {
				t.Errorf("DriverOf(%q) = (%q, %q), want (%q, %q)",
					tc.root, driver, rest, tc.wantDriver, tc.wantRest)
			}
			store, err := New(tc.root, fts.Layout{}, nil)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("unknown driver %q built a store instead of refusing", driver)
				}
				return
			}
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, ok := store.(*Posix); !ok {
				t.Errorf("driver %q built %T, want *Posix", driver, store)
			}
		})
	}
}

// A store built for a bare-path root still keys indexes the way its layout
// says, and adopts one left at a legacy location. The layout is the engine's;
// executing it on this medium is the store's.
func TestPrepareAdoptsALegacyLocation(t *testing.T) {
	root := t.TempDir()
	layout := fts.Layout{
		Dir: func(root string, user fts.UserRef) string {
			return filepath.Join(root, user.Username, "idx")
		},
		Legacy: func(root string, _ fts.UserRef) []string {
			return []string{filepath.Join(root, "old", "INBOX", "idx")}
		},
	}
	user := fts.UserRef{Username: "u", IndexRoot: root}

	legacy := filepath.Join(root, "old", "INBOX", "idx")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "marker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := NewPosix(layout, nil)
	dir, err := p.Prepare(user)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if want := filepath.Join(root, "u", "idx"); dir != want {
		t.Errorf("Prepare = %q, want %q", dir, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); err != nil {
		t.Errorf("the legacy index was not adopted: %v", err)
	}
	// The shell the move left behind goes, or "did the migration run" cannot
	// be read off the tree (#1195).
	if _, err := os.Stat(filepath.Join(root, "old")); !os.IsNotExist(err) {
		t.Errorf("empty parents of the legacy location survived: %v", err)
	}
}

// Prepare must not create anything: an engine that only reads a mailbox it has
// never indexed would otherwise leave a directory behind for every folder it
// looked at.
func TestPrepareCreatesNothing(t *testing.T) {
	root := t.TempDir()
	p := NewPosix(fts.Layout{
		Dir: func(root string, _ fts.UserRef) string {
			return filepath.Join(root, "idx")
		},
	}, nil)
	dir, err := p.Prepare(fts.UserRef{IndexRoot: root})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("Prepare created %s (stat err %v)", dir, err)
	}
	if err := p.Create(dir); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("Create left nothing at %s: %v", dir, err)
	}
}
