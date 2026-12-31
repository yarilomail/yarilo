package ftsservice

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// A pass given up after its busy retries takes its folder's deferred
// retractions with it: counted, and logged at Warn with the folder and the UID
// range; a pass with none logs no such line.
func TestDroppedRetractionsAreCountedAndLogged(t *testing.T) {
	const dropped = "fts: deferred retractions dropped after repeated lock contention"
	rows := []struct {
		name string
		uids []uint32
		want map[string]string
	}{
		{"two deferred", []uint32{41, 7}, map[string]string{"level": "WARN", "user": "u27@d00001.test",
			"folder": "INBOX", "count": "2", "min_uid": "7", "max_uid": "41", "held_by": "unknown"}},
		{"none deferred", nil, nil},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(prev) })
			s := &Service{queue: newQueue(), opts: Options{BusyRetries: 1, BusyRetryDelay: time.Hour, BusyRetryMaxDelay: time.Hour}}
			j := job{user: "u27@d00001.test", mbox: fts.MailboxRef{Name: "INBOX"}}
			for _, uid := range r.uids {
				s.retract.add(j.key(), uid)
			}
			before := testutil.ToFloat64(metricRetractionsDropped)
			s.deferJob(j, locks.ErrBusy)
			var line map[string]any
			for _, l := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var m map[string]any
				if json.Unmarshal(l, &m) == nil && m["msg"] == dropped {
					line = m
				}
			}
			gotCount := testutil.ToFloat64(metricRetractionsDropped) - before
			if r.want == nil {
				if line != nil || gotCount != 0 {
					t.Errorf("line %v, counter +%v; want neither for a folder with nothing deferred", line, gotCount)
				}
				return
			}
			if gotCount != 1 {
				t.Errorf("fts_index_retractions_dropped_total went up by %v, want 1", gotCount)
			}
			if line == nil {
				t.Fatalf("no %q line in %s", dropped, logs.String())
			}
			for k, v := range r.want {
				if got := fmt.Sprint(line[k]); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
			if _, left := s.retract.take(j.key()); left {
				t.Error("the dropped retractions are still held for a later pass")
			}
		})
	}
}

// Only a held index defers an EXPUNGE; any other failure is the caller's to see.
func TestOnlyAHeldIndexDefersAnExpunge(t *testing.T) {
	rows := []struct {
		name string
		err  error
		want bool
	}{
		{"yarilo-locks busy", fmt.Errorf("fts: lock x: %w", locks.ErrBusy), true},
		{"search database lock", errors.New("flatcurve: DatabaseLockError: Unable to get write lock"), true},
		{"no error", nil, false},
		{"another failure", errors.New("flatcurve: disk full"), false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			s := &Service{queue: newQueue()}
			got := s.deferRetraction("u@test.com", fts.MailboxRef{Name: "INBOX"}, 3, r.err)
			_, held := s.retract.take(jobKey{user: "u@test.com", folder: "INBOX"})
			if got != r.want || held != r.want || (s.queue.depth() == 1) != r.want {
				t.Errorf("deferred %v, entry %v, queued %d; want %v for each", got, held, s.queue.depth(), r.want)
			}
		})
	}
}

// A reconcile that failed puts its entry back merged with what came meanwhile,
// so no deferred EXPUNGE is forgotten.
func TestAFailedReconcileKeepsItsRetractions(t *testing.T) {
	var r retractions
	key := jobKey{user: "u@test.com", folder: "INBOX"}
	for _, uid := range []uint32{5, 9} {
		r.add(key, uid)
	}
	p, _ := r.take(key)
	r.add(key, 2)
	r.add(key, 12)
	r.putBack(key, p)
	got, _ := r.take(key)
	if want := (retraction{count: 4, minUID: 2, maxUID: 12}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// An excess is due when its first sighting is at least the set time old: a
// later sighting keeps the first time, a clear starts over, and each folder
// counts on its own (#3103, #3120).
func TestAnExcessIsDueTheSetTimeAfterItsFirstSighting(t *testing.T) {
	a, b := jobKey{user: "u@test.com", folder: "INBOX"}, jobKey{user: "u@test.com", folder: "Archive"}
	t0 := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	type step struct {
		op  string
		key jobKey
		at  time.Duration
		due bool
		age time.Duration
	}
	rows := []struct {
		name  string
		after time.Duration
		steps []step
	}{
		{"5 s", 5 * time.Second, []step{
			{"see", a, 0, false, 0},
			{"see", b, time.Second, false, 0},
			{"see", a, 4999 * time.Millisecond, false, 4999 * time.Millisecond},
			{"see", a, 5 * time.Second, true, 5 * time.Second},
			{"see", b, 5 * time.Second, false, 4 * time.Second},
			{"see", a, 6 * time.Second, true, 6 * time.Second},
			{"clear", a, 0, false, 0},
			{"see", a, 7 * time.Second, false, 0},
			{"see", a, 11999 * time.Millisecond, false, 4999 * time.Millisecond},
			{"see", a, 12 * time.Second, true, 5 * time.Second},
			{"see", b, 6 * time.Second, true, 5 * time.Second},
		}},
		{"0", 0, []step{
			{"see", a, 0, false, 0},
			{"see", a, 0, true, 0},
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			var e excessSeen
			for i, s := range r.steps {
				if s.op == "clear" {
					e.clear(s.key)
					continue
				}
				due, age := e.due(s.key, t0.Add(s.at), r.after)
				if due != s.due || age != s.age {
					t.Errorf("step %d: due(%s, +%v) = %v, %v; want %v, %v", i, s.key.folder, s.at, due, age, s.due, s.age)
				}
			}
		})
	}
}
