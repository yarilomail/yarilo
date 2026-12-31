package ftsproto

import (
	"bufio"
	"net"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
)

// A STATUS reply carries the job state and the pass's progress; the forms of
// the servers from before them, and a state the client does not know, are
// refused, not read as a state (#3064, #3092).
func TestAStatusReplyNamesTheJobState(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		want        fts.Status
		refused     string
	}{
		{"queued", "OK\t5\t9\tqueued\t5", fts.Status{LastUID: 5, Checksum: 9, Job: fts.JobQueued, Progress: 5}, ""},
		{"running, ahead of the checkpoint", "OK\t5\t9\trunning\t83", fts.Status{LastUID: 5, Checksum: 9, Job: fts.JobRunning, Progress: 83}, ""},
		{"committing", "OK\t5\t9\tcommitting\t83", fts.Status{LastUID: 5, Checksum: 9, Job: fts.JobCommitting, Progress: 83}, ""},
		{"a server from before the state", "OK\t5\t9", fts.Status{}, "bad STATUS payload"},
		{"a server from before the progress", "OK\t5\t9\trunning", fts.Status{}, "bad STATUS payload"},
		{"a state the client does not know", "OK\t5\t9\tparked\t5", fts.Status{}, "names no job state"},
		{"not a number", "OK\tfive\t9\tidle\t5", fts.Status{}, "bad STATUS payload"},
		{"progress not a number", "OK\t5\t9\tidle\tfive", fts.Status{}, "bad STATUS payload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := net.Pipe()
			t.Cleanup(func() { c.Close(); s.Close() }) //nolint:errcheck
			go func() {
				if _, err := bufio.NewReader(s).ReadString('\n'); err == nil {
					s.Write([]byte(tc.reply + "\n")) //nolint:errcheck
				}
			}()
			r := &Remote{conn: c, br: bufio.NewReader(c)}
			got, err := r.Status("u@x", fts.MailboxRef{Name: "INBOX", GUID: "g", UIDValidity: 1})
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("status %+v, %v; want it refused: %s", got, err, tc.refused)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Errorf("status %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}
