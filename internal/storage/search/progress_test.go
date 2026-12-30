package search

import (
	"errors"
	"testing"
	"time"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// running is a running pass at checkpoint last that has handled up to progress.
func running(last, progress uint32) scripted {
	return scripted{st: fts.Status{LastUID: last, Job: fts.JobRunning, Progress: progress}}
}

// A pass whose progress moves is waited for while the checkpoint waits for its
// commit; one whose progress stops is a stall like a flat checkpoint; progress
// before the first commit of a new index is a started index (#3092). Polls are
// 1 ms apart and a stall is 10 of them.
func TestThePassProgressIsAMove(t *testing.T) {
	c := &imaplib.SearchCriteria{Body: []string{"needle"}}
	_, msgs, _ := folderOf(t)
	ref := RefOf(&mailbox.Folder{Name: "INBOX", GUID: [16]byte{1}})
	moving := func(last uint32, n int) []scripted {
		out := make([]scripted, n)
		for i := range out {
			out[i] = running(last, last+uint32(i))
		}
		return out
	}
	done := scripted{st: fts.Status{LastUID: 3, Job: fts.JobRunning, Progress: 3}}
	for _, tc := range []struct {
		name     string
		script   []scripted
		answered bool
		reason   string
		maxPolls int
	}{
		{name: "progress moving with a flat checkpoint, past the stall time",
			script: append(append([]scripted{running(1, 1)}, moving(1, 50)...), done), answered: true},
		{name: "progress that stops",
			script: append(append([]scripted{running(1, 1)}, moving(1, 5)...), running(1, 5)), reason: "no progress", maxPolls: 20},
		// CatchUp's own STATUS, then the 10 flat polls of the stall: the first
		// poll sets where progress stands and is flat, not a move.
		{name: "progress flat from the first poll",
			script: []scripted{running(1, 5)}, reason: "no progress", maxPolls: 11},
		{name: "progress before the first commit, past the grace",
			script: append(append([]scripted{running(0, 0)}, moving(0, 50)...), done), answered: true},
		{name: "progress before the first commit, past the grace, then it stops",
			script: append(append([]scripted{running(0, 0)}, moving(0, 50)...), running(0, 49)), reason: "no progress", maxPolls: 70},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &scriptedIndex{fakeIndex: fakeIndex{definite: []uint32{1}}, script: tc.script}
			o := Options{Client: idx, Chain: chain(t), Enabled: true, AddMissing: "priority", Protocol: "progress-test",
				Timeout: 5 * time.Second, FirstIndexGrace: 20 * time.Millisecond, PollInterval: time.Millisecond, StallTimeout: 10 * time.Millisecond}
			before := testutil.ToFloat64(metricGaveUp.WithLabelValues("progress-test", tc.reason))
			p, err := o.Plan("u", ref, c, msgs)
			if tc.answered {
				if err != nil || p == nil || !p.Covered[1] {
					t.Errorf("plan %v, %v; want the index's answer", p, err)
				}
				return
			}
			if !errors.Is(err, ErrStillIndexing) {
				t.Errorf("plan answered %v, want ErrStillIndexing", err)
			}
			if got := testutil.ToFloat64(metricGaveUp.WithLabelValues("progress-test", tc.reason)) - before; got != 1 {
				t.Errorf("gave up %v times with %q, want once", got, tc.reason)
			}
			idx.mu.Lock()
			defer idx.mu.Unlock()
			if idx.statuses > tc.maxPolls {
				t.Errorf("%d STATUS calls, want at most %d: it waited past the stall", idx.statuses, tc.maxPolls)
			}
		})
	}
}
