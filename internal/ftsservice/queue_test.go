package ftsservice

import (
	"context"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

func TestQueueOrderAndPrepend(t *testing.T) {
	q := newQueue()
	mb := fts.MailboxRef{Name: "INBOX"}
	q.push(job{user: "a", mbox: mb}, false)
	q.push(job{user: "b", mbox: mb}, false)
	q.push(job{user: "urgent", mbox: mb}, true) // PREPEND jumps the line
	q.push(job{user: "c", mbox: mb}, false)

	want := []string{"urgent", "a", "b", "c"}
	for _, w := range want {
		j, ok := q.pop(context.Background())
		if !ok || j.user != w {
			t.Fatalf("pop = %q/%v, want %q", j.user, ok, w)
		}
	}
}

func TestQueueCloseUnblocks(t *testing.T) {
	q := newQueue()
	done := make(chan bool)
	go func() {
		_, ok := q.pop(context.Background())
		done <- ok
	}()
	q.close()
	if ok := <-done; ok {
		t.Fatal("pop on closed queue must report !ok")
	}
	// push after close is a no-op
	q.push(job{user: "x"}, false)
	if _, ok := q.pop(context.Background()); ok {
		t.Fatal("closed queue must stay empty")
	}
}

func TestQueueContextCancel(t *testing.T) {
	q := newQueue()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() {
		_, ok := q.pop(ctx)
		done <- ok
	}()
	cancel()
	if ok := <-done; ok {
		t.Fatal("pop must unblock on context cancel")
	}
}

// A running pass reads as committing only while its commit runs, with its
// progress; a pass that is not running has no commit to report (#3111).
func TestAPassReadsAsCommittingWhileItsCommitRuns(t *testing.T) {
	mb := fts.MailboxRef{Name: "INBOX"}
	for _, tc := range []struct {
		name         string
		run          bool
		during, then fts.JobState
	}{
		{name: "running pass", run: true, during: fts.JobCommitting, then: fts.JobRunning},
		{name: "queued pass", run: false, during: fts.JobQueued, then: fts.JobQueued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newQueue()
			j := job{user: "u", mbox: mb}
			q.push(j, false)
			if tc.run {
				if _, ok := q.pop(context.Background()); !ok {
					t.Fatal("no pass popped")
				}
				q.progressed(j.key(), 40)
			}
			var during fts.JobState
			if err := q.commit(j.key(), func() error { during, _ = q.state(j.key()); return nil }); err != nil {
				t.Fatal(err)
			}
			then, _ := q.state(j.key())
			if during != tc.during || then != tc.then {
				t.Errorf("state during the commit %q, after %q; want %q, %q", during, then, tc.during, tc.then)
			}
			if _, p := q.state(j.key()); tc.run && p != 40 {
				t.Errorf("progress %d after the commit, want 40", p)
			}
		})
	}
}
