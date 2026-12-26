package guard_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/yarilomail/yarilo/v2/internal/warden"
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
      session_ttl: 96
      sweep_interval: 17
      subscriber_outbox: 18
      client_dial_timeout: 19
      client_attempts: 20
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	want := [8]int{11, 12, 13, 96, 17, 18, 19, 20}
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

func wardenKeys(c config.WardenServiceConfig) [8]int {
	return [8]int{
		c.RedisOpTimeout, c.RedisProbeTimeout, c.RedisScanCount, c.SessionTTL,
		c.SweepInterval, c.SubscriberOutbox, c.ClientDialTimeout, c.ClientAttempts,
	}
}

// yarilo-auth sleeps the penalty delays and yarilo-warden caps the count and
// ages the entry by them: both pods mount the one ConfigMap, so both read the
// same list, and what each derives from it agrees.
func TestPenaltyDelaysReachAuthAndWardenFromOneConfigMap(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "components:\n  auth:\n    penalty:\n      enabled: true\n      delays: [1, 3, 9]\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	configMaps := map[string]string{} // workload → the ConfigMap at /etc/yarilo
	for _, doc := range strings.Split(string(out), "\n---\n") {
		var w struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							VolumeMounts []struct {
								Name      string `yaml:"name"`
								MountPath string `yaml:"mountPath"`
							} `yaml:"volumeMounts"`
						} `yaml:"containers"`
						Volumes []struct {
							Name      string `yaml:"name"`
							ConfigMap struct {
								Name string `yaml:"name"`
							} `yaml:"configMap"`
						} `yaml:"volumes"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if yaml.Unmarshal([]byte(doc), &w) != nil || w.Kind != "Deployment" {
			continue
		}
		if !strings.HasSuffix(w.Metadata.Name, "-auth") && !strings.HasSuffix(w.Metadata.Name, "-warden") {
			continue
		}
		ps := w.Spec.Template.Spec
		for _, m := range ps.Containers[0].VolumeMounts {
			for _, v := range ps.Volumes {
				if m.MountPath == "/etc/yarilo" && v.Name == m.Name {
					configMaps[w.Metadata.Name] = v.ConfigMap.Name
				}
			}
		}
	}
	if len(configMaps) != 2 {
		t.Fatalf("config of the auth and warden pods: %v, want both", configMaps)
	}
	if cms := slices.Compact(slices.Sorted(func(yield func(string) bool) {
		for _, cm := range configMaps {
			if !yield(cm) {
				return
			}
		}
	})); len(cms) != 1 || cms[0] == "" {
		t.Fatalf("auth and warden read different ConfigMaps: %v", configMaps)
	}

	cfg := loadRendered(t, out)
	wait := warden.PenaltyDelays(cfg.Auth.Penalty.Delays)
	tu := warden.TuningFrom(cfg)
	if tu.MaxPenalty != 3 || tu.PenaltyDecay != 13*time.Second || wait(tu.MaxPenalty) != 9 || wait(tu.MaxPenalty+1) != 9 {
		t.Fatalf("warden cap %d and decay %v, auth waits %d at the cap; want 3, 13s and 9",
			tu.MaxPenalty, tu.PenaltyDecay, wait(tu.MaxPenalty))
	}
}
