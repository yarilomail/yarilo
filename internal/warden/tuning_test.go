package warden

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// tuning is the defaults with the penalty decay and session TTL a test needs.
func tuning(decay, ttl time.Duration) Tuning {
	t := TuningFrom(config.Defaults().WardenService)
	t.PenaltyDecay, t.SessionTTL = decay, ttl
	return t
}

// Every field comes from its own key, in seconds where it is a time.
func TestTuningFromReadsEveryKey(t *testing.T) {
	t.Parallel()
	got := TuningFrom(config.WardenServiceConfig{
		PenaltyDecay: 1, MaxPenalty: 2, SessionTTL: 3, SweepInterval: 4,
		RedisOpTimeout: 5, RedisScanCount: 6, SubscriberOutbox: 7,
	})
	want := Tuning{
		PenaltyDecay: time.Second, MaxPenalty: 2, SessionTTL: 3 * time.Second, SweepInterval: 4 * time.Second,
		RedisOpTimeout: 5 * time.Second, ScanCount: 6, SubscriberOutbox: 7,
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
