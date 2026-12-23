package warden

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// tuning is the defaults with the penalty decay and session TTL a test needs.
func tuning(decay, ttl time.Duration) Tuning {
	t := TuningFrom(config.Defaults())
	t.PenaltyDecay, t.SessionTTL = decay, ttl
	return t
}

// Every field comes from its own key, in seconds where it is a time; the
// count cap and the entry's life come from the penalty delays.
func TestTuningFromReadsEveryKey(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	cfg.Auth.Penalty.Delays = []int{1, 2, 7}
	cfg.WardenService = config.WardenServiceConfig{
		SessionTTL: 3, SweepInterval: 4, RedisOpTimeout: 5, RedisScanCount: 6, SubscriberOutbox: 7,
	}
	got := TuningFrom(cfg)
	want := Tuning{
		PenaltyDecay: 10 * time.Second, MaxPenalty: 3, SessionTTL: 3 * time.Second, SweepInterval: 4 * time.Second,
		RedisOpTimeout: 5 * time.Second, ScanCount: 6, SubscriberOutbox: 7,
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
