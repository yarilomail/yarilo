package search

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	imaplib "github.com/emersion/go-imap/v2"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// refusingIndex fails every PREPEND.
type refusingIndex struct{ scriptedIndex }

func (r *refusingIndex) Prepend(string, fts.MailboxRef, uint32) error {
	return ftsproto.ErrUnavailable
}

// A catch-up that does not catch up is counted once, by its reason and under
// the caller's protocol; the read fallback is counted when it stands in
// (#3091). Each row has its own protocol, so the counts are its own.
func TestACatchUpThatGivesUpIsCounted(t *testing.T) {
	_, msgs, _ := folderOf(t)
	ref := RefOf(&mailbox.Folder{Name: "INBOX", GUID: [16]byte{1}})
	down := errors.New("ftsproto: read: EOF")
	reasons := []string{"status error", "prepend error", "no progress", "timed out", "first index not built within the timeout"}
	for _, tc := range []struct {
		protocol string
		client   ftsproto.Client
		timeout  time.Duration
		fallback bool
		want     string
	}{
		{"t-status", &scriptedIndex{script: []scripted{{err: down}}}, time.Second, false, "status error"},
		{"t-prepend", &refusingIndex{scriptedIndex{script: []scripted{at(1, fts.JobRunning)}}}, time.Second, false, "prepend error"},
		{"t-stall", &scriptedIndex{script: []scripted{at(1, fts.JobRunning)}}, 5 * time.Second, false, "no progress"},
		{"t-timeout", &scriptedIndex{script: []scripted{at(1, fts.JobQueued)}}, 200 * time.Millisecond, false, "timed out"},
		{"t-cold", &scriptedIndex{script: []scripted{at(0, fts.JobQueued)}}, 200 * time.Millisecond, false, "first index not built within the timeout"},
		{"t-stall-fallback", &scriptedIndex{script: []scripted{at(1, fts.JobRunning)}}, 5 * time.Second, true, "no progress"},
		{"t-caught-up", &scriptedIndex{script: []scripted{at(1, fts.JobRunning), at(3, fts.JobRunning)}}, 5 * time.Second, false, ""},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			o := Options{Client: tc.client, AddMissing: "priority", Timeout: tc.timeout, ReadFallback: tc.fallback,
				FirstIndexGrace: time.Minute, PollInterval: 10 * time.Millisecond, StallTimeout: 40 * time.Millisecond,
				Protocol: tc.protocol}
			scan, _ := o.CatchUp("u", ref, msgs)
			for _, r := range reasons {
				want := 0.0
				if r == tc.want {
					want = 1
				}
				if got := testutil.ToFloat64(metricGaveUp.WithLabelValues(tc.protocol, r)); got != want {
					t.Errorf("%s counted %v, want %v", r, got, want)
				}
			}
			want := 0.0
			if tc.fallback {
				want = 1
			}
			if got := testutil.ToFloat64(metricReadFallback.WithLabelValues(tc.protocol)); got != want || scan != tc.fallback {
				t.Errorf("read fallback counted %v, scan %v; want %v, %v", got, scan, want, tc.fallback)
			}
		})
	}
}

// A lookup the index fails is a read fallback when a scan stands in: for SEARCH
// under fts_search_read_fallback, and always for a rule, which nobody retries.
func TestAFailedLookupThatIsScannedIsCounted(t *testing.T) {
	c := &imaplib.SearchCriteria{Body: []string{"needle"}}
	f, msgs, _ := folderOf(t)
	ref := RefOf(f)
	refused := errors.New("engine down")
	for _, tc := range []struct {
		protocol string
		fallback bool
		run      func(o Options)
		want     float64
	}{
		{"l-search-fallback", true, func(o Options) { _, _ = o.Plan("u", ref, c, msgs) }, 1},
		{"l-search-no-fallback", false, func(o Options) { _, _ = o.Plan("u", ref, c, msgs) }, 0},
		{"l-rule", false, func(o Options) { _ = o.folderPlan("u", f, c, msgs) }, 1},
		{"l-rule-behind", false, func(o Options) {
			o.Client = &fakeIndex{indexed: 1}
			_ = o.folderPlan("u", f, c, msgs)
		}, 1},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			o := Options{Client: &fakeIndex{indexed: 3, err: refused}, Chain: chain(t), Enabled: true,
				AddMissing: "priority", Timeout: time.Second, ReadFallback: tc.fallback, Protocol: tc.protocol}
			tc.run(o)
			if got := testutil.ToFloat64(metricReadFallback.WithLabelValues(tc.protocol)); got != tc.want {
				t.Errorf("read fallback counted %v, want %v", got, tc.want)
			}
		})
	}
}
