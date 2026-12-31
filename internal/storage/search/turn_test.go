package search

import (
	"errors"
	"sync"
	"testing"
	"time"

	imaplib "github.com/emersion/go-imap/v2"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// scriptedIndex answers STATUS from a script, one entry per call, the last
// repeated, or the whole script again with loop; it counts the calls and the
// PREPENDs.
type scriptedIndex struct {
	fakeIndex
	mu       sync.Mutex
	script   []scripted
	loop     bool
	statuses int
	prepends int
}

type scripted struct {
	st  fts.Status
	err error
}

func (s *scriptedIndex) Status(string, fts.MailboxRef) (fts.Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses++
	v := s.script[0]
	switch {
	case s.loop:
		s.script = append(s.script[1:], v)
	case len(s.script) > 1:
		s.script = s.script[1:]
	}
	return v.st, v.err
}

func (s *scriptedIndex) Prepend(string, fts.MailboxRef, uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prepends++
	return nil
}

// times repeats one status n times.
func times(n int, st fts.Status) []scripted {
	out := make([]scripted, n)
	for i := range out {
		out[i] = scripted{st: st}
	}
	return out
}

// A search waits out a pass that has not had its turn, queued behind another
// user or deferred on a busy folder, longer than the stall time; it gives up
// within the stall time on a running pass that does not move, and at once on
// a service that is gone (#3064). The script counts polls: 1 ms apart, a
// stall is 10 of them.
func TestASearchWaitsForAPassThatHasNotHadItsTurn(t *testing.T) {
	c := &imaplib.SearchCriteria{Body: []string{"needle"}}
	_, msgs, _ := folderOf(t)
	ref := RefOf(&mailbox.Folder{Name: "INBOX", GUID: [16]byte{1}})
	behind := func(job fts.JobState) fts.Status { return fts.Status{LastUID: 1, Job: job} }
	done := fts.Status{LastUID: 3, Job: fts.JobRunning}
	for _, tc := range []struct {
		name     string
		script   []scripted
		loop     bool
		answered bool
		err      error
		// maxPolls bounds the STATUS calls; prepends counts the asks, the
		// first CatchUp's included.
		maxPolls, prepends int
	}{
		{name: "a worker busy with another user past the stall time",
			script: append(append([]scripted{{st: behind(fts.JobQueued)}}, times(50, behind(fts.JobQueued))...), scripted{st: done}), answered: true},
		{name: "a pass deferred on a busy folder, then the folder freed",
			script: append(append([]scripted{{st: behind(fts.JobQueued)}}, times(50, behind(fts.JobDeferred))...), scripted{st: done}), answered: true},
		{name: "a pass gone, asked for again once",
			script: append(append([]scripted{{st: behind(fts.JobQueued)}}, times(3, behind(fts.JobIdle))...), scripted{st: done}), answered: true, prepends: 2},
		{name: "a pass that ran and left the checkpoint, idle on every poll",
			script: []scripted{{st: behind(fts.JobQueued)}, {st: behind(fts.JobIdle)}}, err: ErrStillIndexing, maxPolls: 12, prepends: 2},
		// 10 counted polls, the re-asked pass's first queued poll not counted,
		// and the first status of CatchUp.
		{name: "idle, queued, running in a circle with a flat checkpoint",
			script: []scripted{{st: behind(fts.JobIdle)}, {st: behind(fts.JobQueued)}, {st: behind(fts.JobRunning)}}, loop: true,
			err: ErrStillIndexing, maxPolls: 15, prepends: 2},
		{name: "a pass asked for again waits its turn",
			script:   append(append([]scripted{{st: behind(fts.JobQueued)}, {st: behind(fts.JobIdle)}}, times(50, behind(fts.JobQueued))...), scripted{st: done}),
			answered: true, prepends: 2},
		{name: "idle again after the second ask counts at once",
			script: append(append([]scripted{{st: behind(fts.JobQueued)}, {st: behind(fts.JobIdle)}, {st: behind(fts.JobIdle)}}, times(50, behind(fts.JobQueued))...), scripted{st: done}),
			err:    ErrStillIndexing, maxPolls: 13, prepends: 2},
		{name: "a pass committing past the stall time",
			script: append(append([]scripted{{st: behind(fts.JobQueued)}}, times(50, behind(fts.JobCommitting))...), scripted{st: done}), answered: true},
		{name: "committing past the stall time, then running flat",
			script: append(append([]scripted{{st: behind(fts.JobQueued)}}, times(50, behind(fts.JobCommitting))...), scripted{st: behind(fts.JobRunning)}),
			err:    ErrStillIndexing, maxPolls: 62},
		// The pass had its turn: a queued pass after its commit is a stall.
		{name: "committing, then queued with a flat checkpoint",
			script: append(append([]scripted{{st: behind(fts.JobQueued)}}, times(30, behind(fts.JobCommitting))...), times(50, behind(fts.JobQueued))...),
			err:    ErrStillIndexing, maxPolls: 42},
		{name: "a running pass that does not move",
			script: append([]scripted{{st: behind(fts.JobQueued)}}, times(1, behind(fts.JobRunning))...), err: ErrStillIndexing, maxPolls: 12},
		{name: "the index service gone",
			script: []scripted{{st: behind(fts.JobQueued)}, {err: ftsproto.ErrUnavailable}}, err: ftsproto.ErrUnavailable, maxPolls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &scriptedIndex{fakeIndex: fakeIndex{definite: []uint32{1}}, script: tc.script, loop: tc.loop}
			o := Options{Client: idx, Chain: chain(t), Enabled: true, AddMissing: "priority",
				Timeout: 5 * time.Second, FirstIndexGrace: time.Second, PollInterval: time.Millisecond, StallTimeout: 10 * time.Millisecond}
			p, err := o.Plan("u", ref, c, msgs)
			if tc.answered {
				if err != nil || p == nil || !p.Covered[1] {
					t.Errorf("plan %v, %v; want the index's answer", p, err)
				}
			} else if !errors.Is(err, tc.err) {
				t.Errorf("plan answered %v, want %v", err, tc.err)
			}
			idx.mu.Lock()
			defer idx.mu.Unlock()
			if tc.maxPolls > 0 && idx.statuses > tc.maxPolls {
				t.Errorf("%d STATUS calls, want at most %d: it waited past the stall", idx.statuses, tc.maxPolls)
			}
			if tc.prepends > 0 && idx.prepends != tc.prepends {
				t.Errorf("%d PREPENDs, want %d", idx.prepends, tc.prepends)
			}
		})
	}
}
