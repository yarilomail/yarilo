package search

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func at(uid uint32, job fts.JobState) scripted {
	return scripted{st: fts.Status{LastUID: uid, Job: job}}
}

// The giving-up line carries the state of the pass at the last poll, the time
// waited and the checkpoint when the wait began (#3092).
func TestTheGivingUpLineCarriesTheWait(t *testing.T) {
	_, msgs, _ := folderOf(t)
	ref := RefOf(&mailbox.Folder{Name: "INBOX", GUID: [16]byte{1}})
	down := errors.New("ftsproto: read: EOF")
	for _, tc := range []struct {
		name               string
		polls              []scripted
		timeout            time.Duration
		reason, job        string
		start, indexed     float64
		minWait, maxWaitMs float64
	}{
		{"a stall after a move", []scripted{at(1, fts.JobRunning), at(2, fts.JobRunning)}, 5 * time.Second,
			"no progress", "running", 1, 2, 40, 2000},
		{"queued, then a running pass that stalls", []scripted{at(1, fts.JobQueued), at(1, fts.JobQueued), at(1, fts.JobRunning)}, 5 * time.Second,
			"no progress", "running", 1, 1, 40, 2000},
		{"a queued pass to the timeout", []scripted{at(1, fts.JobQueued)}, 300 * time.Millisecond,
			"timed out", "queued", 1, 1, 300, 1300},
		{"the service gone after a deferred poll", []scripted{at(1, fts.JobRunning), at(1, fts.JobDeferred), {err: down}}, 5 * time.Second,
			"status error", "deferred", 1, 1, 0, 2000},
		{"the service gone at the first poll", []scripted{at(1, fts.JobRunning), {err: down}}, 5 * time.Second,
			"status error", "none", 1, 1, 0, 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			idx := &scriptedIndex{script: tc.polls}
			o := Options{Client: idx, AddMissing: "priority", Timeout: tc.timeout,
				PollInterval: 10 * time.Millisecond, StallTimeout: 40 * time.Millisecond}
			if _, err := o.CatchUp("u", ref, msgs); err == nil {
				t.Fatal("the catch-up did not give up")
			}
			var line map[string]any
			for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
				if strings.Contains(l, `"search: fts catch-up giving up"`) {
					if err := json.Unmarshal([]byte(l), &line); err != nil {
						t.Fatal(err)
					}
				}
			}
			if line == nil {
				t.Fatalf("no giving-up line in %q", buf.String())
			}
			if line["reason"] != tc.reason || line["job"] != tc.job || line["start"] != tc.start || line["indexed"] != tc.indexed {
				t.Errorf("reason %v job %v start %v indexed %v, want %s %s %v %v",
					line["reason"], line["job"], line["start"], line["indexed"], tc.reason, tc.job, tc.start, tc.indexed)
			}
			if w, ok := line["waited_ms"].(float64); !ok || w < tc.minWait || w >= tc.maxWaitMs {
				t.Errorf("waited_ms %v, want %v to %v", line["waited_ms"], tc.minWait, tc.maxWaitMs)
			}
		})
	}
}
