package imap_test

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// readFallbacks is search_read_fallback_total for a protocol; 0 before its
// first count.
func readFallbacks(t *testing.T, protocol string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "search_read_fallback_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "protocol" && l.GetValue() == protocol {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// A SEARCH over a virtual mailbox whose index lookup fails is answered by
// reading the copies, and counted as a read fallback of IMAP (#3091).
func TestAVirtualSearchReadInPlaceOfTheIndexIsCounted(t *testing.T) {
	fake := &fakeFTS{setErr: errors.New("engine down")}
	conn, rd := virtualServerFTS(t, map[string]string{"All": "INBOX\nArchive\n"},
		func(t *testing.T, box mailbox.UserMailbox, ui mailbox.UserIndex) {
			saveInto(t, box, ui, "INBOX", 1, "alpha needle", nil)
			saveInto(t, box, ui, "Archive", 1, "gamma needle", nil)
		}, fake)
	if got := existsCount(t, conn, rd, "a2", "Virtual/All"); got != 2 {
		t.Fatalf("EXISTS = %d, want 2", got)
	}
	before := readFallbacks(t, "imap")
	if got := searchUIDs(t, conn, rd, "a3", "TEXT needle"); len(got) != 2 {
		t.Errorf("SEARCH answered %v, want both copies read", got)
	}
	if d := readFallbacks(t, "imap") - before; d != 1 {
		t.Errorf("read fallbacks of imap counted %v, want 1", d)
	}
}
