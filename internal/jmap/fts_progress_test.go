package jmap

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// A pass whose progress moves while its checkpoint waits for a commit is
// waited for, past the stall time; one whose progress stops is a stall, as in
// IMAP (#3092).
func TestAJMAPSearchWaitsForAPassThatMoves(t *testing.T) {
	moving := func(n int, last fts.Status) []fts.Status {
		out := make([]fts.Status, 0, n+1)
		for i := 0; i < n; i++ {
			out = append(out, fts.Status{LastUID: 0, Job: fts.JobRunning, Progress: uint32(i)})
		}
		return append(out, last)
	}
	for _, tc := range []struct {
		name     string
		script   []fts.Status
		answered bool
	}{
		{"progress moving, then caught up", moving(50, fts.Status{LastUID: 1, Job: fts.JobRunning, Progress: 1}), true},
		{"progress that stops", moving(5, fts.Status{LastUID: 0, Job: fts.JobRunning, Progress: 4}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubFTS{script: tc.script, byFolder: map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}}
			s := searchServer(t, stub, 4, 8, map[string]string{"INBOX": "needle here"})
			s.opts.FTS.AddMissing = "priority"
			s.opts.FTS.Timeout = 5 * time.Second
			s.opts.FTS.PollInterval, s.opts.FTS.StallTimeout = time.Millisecond, 10*time.Millisecond
			query := `{"accountId":"` + testAccount + `","filter":{"text":"needle"}}`
			if tc.answered {
				if ids := idsOf(t, emailQuery(t, s, query)); len(ids) != 1 {
					t.Errorf("ids = %v, want the hit once the pass caught up", ids)
				}
				return
			}
			if err := emailQueryError(t, s, query); err["type"] != "serverUnavailable" {
				t.Errorf("type = %v, want serverUnavailable", err["type"])
			}
		})
	}
}
