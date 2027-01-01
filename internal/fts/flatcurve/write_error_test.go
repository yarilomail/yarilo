//go:build flatcurve

package flatcurve

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// A document, a commit or a checkpoint the index cannot store answers with a
// WriteError, so the caller does not take it for a fault of the message (#3133).
func TestAFailedStoreIsAWriteError(t *testing.T) {
	key := func(uid uint32) fts.BuildKey {
		return fts.BuildKey{UID: uid, GUID: testGUID(uid), Type: fts.KeyBodyPart, ContentType: "text/plain"}
	}
	for _, tc := range []struct {
		name string
		// block stands a file where the index directory must be, or a directory
		// where the checkpoint is written.
		block func(t *testing.T, dir string)
		write func(ui fts.UserIndex, up fts.Update) error
	}{
		{"the document before, at the next message's key", blockShard, func(_ fts.UserIndex, up fts.Update) error {
			_, err := up.SetBuildKey(key(2))
			return err
		}},
		{"a commit", blockShard, func(_ fts.UserIndex, up fts.Update) error { return up.Commit() }},
		{"a checkpoint", func(t *testing.T, dir string) {
			if err := os.MkdirAll(checkpointPath(dir, inbox)+".tmp", 0o700); err != nil {
				t.Fatal(err)
			}
		}, func(ui fts.UserIndex, _ fts.Update) error { return ui.SetCheckpoint(inbox, 1, 1, 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ui, _ := testEngine(t, Options{CommitLimit: 500, MinTermSize: 2, RotateCount: 5000})
			up, err := ui.BeginUpdate(inbox)
			if err != nil {
				t.Fatal(err)
			}
			tc.block(t, ui.(*userIndex).state().dir)
			if ok, kerr := up.SetBuildKey(key(1)); kerr != nil || !ok {
				t.Fatalf("first key: %v, %v", ok, kerr)
			}
			if berr := up.BuildMore([]byte("word")); berr != nil {
				t.Fatal(berr)
			}
			var w *fts.WriteError
			if err := tc.write(ui, up); !errors.As(err, &w) {
				t.Errorf("answered %v, want a WriteError", err)
			}
			if err := up.Rollback(); err != nil {
				t.Error(err)
			}
		})
	}
}

// The last commit of a pass, with its documents already in the shard: the shard
// is gone from the disk, so neither the commit nor the rotate after it succeeds.
func TestAFailedLastCommitIsAWriteError(t *testing.T) {
	ui, _ := testEngine(t, Options{CommitLimit: 500, MinTermSize: 2, RotateCount: 5000, RotateTime: 1})
	up, err := ui.BeginUpdate(inbox)
	if err != nil {
		t.Fatal(err)
	}
	for uid := uint32(1); uid <= 2; uid++ {
		ok, kerr := up.SetBuildKey(fts.BuildKey{UID: uid, GUID: testGUID(uid), Type: fts.KeyBodyPart, ContentType: "text/plain"})
		if kerr != nil || !ok {
			t.Fatalf("key %d: %v, %v", uid, ok, kerr)
		}
		if berr := up.BuildMore([]byte("word")); berr != nil {
			t.Fatal(berr)
		}
	}
	// Only the first document is left, and it is stored.
	if err := up.Rollback(); err != nil {
		t.Fatal(err)
	}
	st := ui.(*userIndex).state()
	if st.cur == nil || st.pending != 1 {
		t.Fatalf("shard open %v, %d documents pending, want one", st.cur != nil, st.pending)
	}
	if err := os.RemoveAll(st.curPath); err != nil {
		t.Fatal(err)
	}
	var w *fts.WriteError
	if err := up.Commit(); !errors.As(err, &w) {
		t.Errorf("answered %v, want a WriteError", err)
	}
}

func blockShard(t *testing.T, dir string) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
