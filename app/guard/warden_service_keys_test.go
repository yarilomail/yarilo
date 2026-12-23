package guard_test

import (
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The warden times and sizes render as the chart's values say: the defaults
// load as config.Defaults(), values of their own reach the config, and an
// explicit 0 renders a configuration the pod refuses.
func TestWardenServiceKeysReachTheConfig(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if got, want := wardenKeys(loadRendered(t, out).WardenService), wardenKeys(config.Defaults().WardenService); got != want {
		t.Fatalf("defaults: %+v, want %+v", got, want)
	}

	out, err = renderWith(t, `
components:
  warden:
    service:
      redis_op_timeout: 11
      redis_probe_timeout: 12
      redis_scan_count: 13
      penalty_decay: 14
      max_penalty: 15
      session_ttl: 16
      sweep_interval: 17
      subscriber_outbox: 18
      client_dial_timeout: 19
      client_attempts: 20
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	want := [10]int{11, 12, 13, 14, 15, 16, 17, 18, 19, 20}
	if got := wardenKeys(loadRendered(t, out).WardenService); got != want {
		t.Fatalf("set: %v, want %v", got, want)
	}

	for _, key := range []string{"redis_op_timeout", "session_ttl", "client_attempts"} {
		out, err = renderWith(t, "components:\n  warden:\n    service:\n      "+key+": 0\n")
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, out)
		}
		if err := loadRenderedErr(t, out); err == nil || !strings.Contains(err.Error(), "warden_service."+key) {
			t.Errorf("%s 0 loaded: %v", key, err)
		}
	}
}

func wardenKeys(c config.WardenServiceConfig) [10]int {
	return [10]int{
		c.RedisOpTimeout, c.RedisProbeTimeout, c.RedisScanCount, c.PenaltyDecay, c.MaxPenalty,
		c.SessionTTL, c.SweepInterval, c.SubscriberOutbox, c.ClientDialTimeout, c.ClientAttempts,
	}
}
