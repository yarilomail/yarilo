//go:build flatcurve

package ftsservice

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// STATUS of a running pass names its state and the last message it handled,
// read at fixed points of the pass: between two messages, and inside each of
// its two commits. The stall rule built on it is in the search.Turn rows (#3114).
func TestAPassReportsItsProgressAndStateOnStatus(t *testing.T) {
	for _, tc := range []struct {
		name         string
		commitLimit  int
		atUID        uint32 // read before this message's write; 0: read in the first commit
		wantJob      fts.JobState
		wantProgress uint32
	}{
		{name: "between two messages", commitLimit: 500, atUID: 100, wantJob: fts.JobRunning, wantProgress: 99},
		{name: "in a commit inside the pass", commitLimit: 50, wantJob: fts.JobCommitting, wantProgress: 60},
		{name: "in the commit at the end of the pass", commitLimit: 500, wantJob: fts.JobCommitting, wantProgress: 160},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, box, uidx := newTestService(t)
			var mu sync.Mutex
			var read []fts.Status
			var armed atomic.Bool
			look := func() {
				st, err := svc.Status(testUser, testMbox)
				if err != nil {
					t.Errorf("status: %v", err)
				}
				mu.Lock()
				read = append(read, st)
				mu.Unlock()
			}
			svc.opts.CommitLimit = tc.commitLimit
			svc.opts.beforeIndexWrite = func(uid uint32) {
				if armed.Load() && tc.atUID != 0 && uid == tc.atUID {
					look()
				}
			}
			svc.opts.beforeCommit = func() {
				mu.Lock()
				first := armed.Load() && tc.atUID == 0 && len(read) == 0
				mu.Unlock()
				if first {
					look()
				}
			}
			for uid := uint32(1); uid <= 10; uid++ {
				saveMessage(t, box, uidx, uid, fmt.Sprintf("warm%d", uid))
			}
			if err := svc.Index(testUser, testMbox, 10, 0); err != nil {
				t.Fatal(err)
			}
			waitIndexedIn(t, svc, testMbox, 10)
			for uid := uint32(11); uid <= 160; uid++ {
				saveMessage(t, box, uidx, uid, fmt.Sprintf("needle%d", uid))
			}
			armed.Store(true)
			if err := svc.Index(testUser, testMbox, 160, 0); err != nil {
				t.Fatal(err)
			}
			waitIndexedIn(t, svc, testMbox, 160)
			// With no pass running, the progress is the checkpoint, not zero.
			deadline := time.Now().Add(5 * time.Second)
			st, err := svc.Status(testUser, testMbox)
			for err == nil && st.Job != fts.JobIdle && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				st, err = svc.Status(testUser, testMbox)
			}
			if err != nil || st.Job != fts.JobIdle || st.Progress != 160 || st.LastUID != 160 {
				t.Errorf("idle status %+v, %v; want progress and last indexed uid 160", st, err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(read) != 1 {
				t.Fatalf("%d status reads at the hook, want 1", len(read))
			}
			if got := read[0]; got.Job != tc.wantJob || got.Progress != tc.wantProgress {
				t.Errorf("status %s with progress %d, want %s with progress %d", got.Job, got.Progress, tc.wantJob, tc.wantProgress)
			}
		})
	}
}
