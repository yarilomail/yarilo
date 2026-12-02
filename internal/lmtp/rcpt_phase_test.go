package lmtp

import (
	"testing"

	dto "github.com/prometheus/client_model/go"
)

func rcptPhaseCount(t *testing.T, phase string) uint64 {
	t.Helper()
	var m dto.Metric
	if err := metricRcptPhaseSeconds.WithLabelValues(phase).(interface{ Write(*dto.Metric) error }).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

// One RCPT admitted by its token observes its userdb, token and mailbox
// phases once each; a refused one stops at the token (docs-internal#363).
func TestARcptObservesEachOfItsPhasesOnce(t *testing.T) {
	st := newTokenStand(t)
	tok := st.issue(t, "alice@example.com", "s1")
	phases := []string{rcptPhaseUserdb, rcptPhaseToken, rcptPhaseMailbox}
	count := func() map[string]uint64 {
		out := map[string]uint64{}
		for _, p := range phases {
			out[p] = rcptPhaseCount(t, p)
		}
		return out
	}

	c := st.dial(t)
	c.cmd("MAIL FROM:<a@ext.test>")
	before := count()
	if r := c.rcpt("alice@example.com", tok); code(r) != "250" {
		t.Fatal(r)
	}
	after := count()
	for _, p := range phases {
		if d := after[p] - before[p]; d != 1 {
			t.Errorf("admitted RCPT: phase %s observed %d times, want 1", p, d)
		}
	}

	before = after
	if r := c.rcpt("bob@example.com", ""); code(r) != "550" {
		t.Fatal(r)
	}
	after = count()
	for p, want := range map[string]uint64{rcptPhaseUserdb: 1, rcptPhaseToken: 1, rcptPhaseMailbox: 0} {
		if d := after[p] - before[p]; d != want {
			t.Errorf("refused RCPT: phase %s observed %d times, want %d", p, d, want)
		}
	}
}
