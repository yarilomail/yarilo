package ftsservice

import (
	"context"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// The queue tells a search where its folder's pass is: none, waiting for a
// worker, in a worker, waiting to retry a busy folder (#3064).
func TestTheQueueReportsTheStateOfAPass(t *testing.T) {
	q := newQueue()
	j := job{user: "u", mbox: fts.MailboxRef{Name: "INBOX"}, front: true}
	key := j.key()
	steps := []struct {
		name string
		do   func()
		want fts.JobState
	}{
		{"nothing asked", func() {}, fts.JobIdle},
		{"asked", func() { q.push(j, true) }, fts.JobQueued},
		{"popped", func() {
			if _, ok := q.pop(context.Background()); !ok {
				t.Fatal("nothing to pop")
			}
		}, fts.JobRunning},
		{"deferred, then its pass released", func() { q.deferred(key); q.done(j) }, fts.JobDeferred},
		{"pushed again by its retry", func() { q.push(j, j.front) }, fts.JobQueued},
	}
	for _, s := range steps {
		s.do()
		if got, _ := q.state(key); got != s.want {
			t.Fatalf("%s: %s, want %s", s.name, got, s.want)
		}
	}
}

// A pass a search asked for that found its folder busy comes back ahead of
// autoindex work queued while it waited.
func TestADeferredSearchPassKeepsItsPlace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		front bool
		first string
	}{
		{"asked for by a search", true, "search"},
		{"autoindex work", false, "background"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The retry comes 200 ms on, after the state is read.
			s := &Service{queue: newQueue(), opts: Options{BusyRetries: 6, BusyRetryDelay: 200 * time.Millisecond, BusyRetryMaxDelay: time.Second}}
			j := job{user: "search", mbox: fts.MailboxRef{Name: "INBOX"}, front: tc.front}
			if !s.deferJob(j, locks.ErrBusy) {
				t.Fatal("a busy folder was not deferred")
			}
			if got, _ := s.queue.state(j.key()); got != fts.JobDeferred {
				t.Fatalf("after the deferral: %s, want deferred", got)
			}
			s.queue.push(job{user: "background", mbox: fts.MailboxRef{Name: "INBOX"}}, false)
			deadline := time.Now().Add(5 * time.Second)
			for st, _ := s.queue.state(j.key()); st == fts.JobDeferred; st, _ = s.queue.state(j.key()) {
				if time.Now().After(deadline) {
					t.Fatal("the retry never came")
				}
				time.Sleep(time.Millisecond)
			}
			got, _ := s.queue.pop(context.Background())
			if got.user != tc.first {
				t.Errorf("popped %s first, want %s", got.user, tc.first)
			}
		})
	}
}
