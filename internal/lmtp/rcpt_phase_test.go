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

// One RCPT admitted by its token observes its token and mailbox phases once
// each, and no userdb phase: the userdb record came with the token, in one
// exchange with yarilo-auth (#2724). A refused one stops at the token.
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
		want := uint64(1)
		if p == rcptPhaseUserdb {
			want = 0
		}
		if d := after[p] - before[p]; d != want {
			t.Errorf("admitted RCPT: phase %s observed %d times, want %d", p, d, want)
		}
	}

	before = after
	if r := c.rcpt("bob@example.com", ""); code(r) != "550" {
		t.Fatal(r)
	}
	after = count()
	for p, want := range map[string]uint64{rcptPhaseUserdb: 0, rcptPhaseToken: 1, rcptPhaseMailbox: 0} {
		if d := after[p] - before[p]; d != want {
			t.Errorf("refused RCPT: phase %s observed %d times, want %d", p, d, want)
		}
	}
}
