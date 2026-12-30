package ftsservice

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// A deferred and a dropped pass name the lock's holder next to the user and the
// folder: the dropped line is the one the stand reads at Warn (#3092).
func TestARefusedPassLogsItsHolder(t *testing.T) {
	named := fmt.Errorf("fts: lock fts:u27@d00001.test:: %w: %w", locks.ErrBusy, &locks.BusyError{
		Resource: "fts:u27@d00001.test:", Wait: 30 * time.Second,
		Holder: locks.Holder{Owner: "yarilo-fts/7/u27@d00001.test/ab12", Site: "fts-index", Peer: "10.1.114.36:41000", Held: 95 * time.Second, HeldKnown: true},
	})
	rows := []struct {
		name    string
		attempt int
		err     error
		msg     string
		level   string
		want    map[string]string
	}{
		{"deferred, named", 0, named, "fts: index job deferred, mailbox is locked", "DEBUG",
			map[string]string{"held_by": "yarilo-fts/7/u27@d00001.test/ab12", "held_site": "fts-index", "held_from": "10.1.114.36:41000", "held_for": "1m35s"}},
		{"dropped, named", 1, named, "fts: index job dropped after repeated lock contention", "WARN",
			map[string]string{"held_by": "yarilo-fts/7/u27@d00001.test/ab12", "held_site": "fts-index", "held_from": "10.1.114.36:41000", "held_for": "1m35s"}},
		{"dropped, nobody named", 1, locks.ErrBusy, "fts: index job dropped after repeated lock contention", "WARN",
			map[string]string{"held_by": "unknown", "held_site": "unknown", "held_from": "unknown", "held_for": "unknown"}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(prev) })
			s := &Service{queue: newQueue(), opts: Options{BusyRetries: 2, BusyRetryDelay: time.Hour, BusyRetryMaxDelay: time.Hour}}
			s.deferJob(job{user: "u27@d00001.test", mbox: fts.MailboxRef{Name: "INBOX"}, attempt: r.attempt}, r.err)
			var line map[string]any
			if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
				t.Fatalf("log %q: %v", logs.String(), err)
			}
			want := map[string]string{"msg": r.msg, "level": r.level, "user": "u27@d00001.test", "folder": "INBOX"}
			for k, v := range r.want {
				want[k] = v
			}
			for k, v := range want {
				if got := fmt.Sprint(line[k]); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
		})
	}
}
