package director

import (
	"reflect"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// testOptions fills what a test leaves unset with the chart's values: the
// package substitutes nothing, the config and these tests do.
func testOptions(o Options) Options {
	fill := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	fillInt := func(n *int, v int) {
		if *n == 0 {
			*n = v
		}
	}
	fill(&o.UserExpire, 900*time.Second)
	fill(&o.PingInterval, 30*time.Second)
	fill(&o.PingTimeout, 10*time.Second)
	fill(&o.WriteTimeout, 10*time.Second)
	fill(&o.AntiEntropyInterval, 3*time.Second)
	fill(&o.SeedPollInterval, 2*time.Second)
	fill(&o.SeedPollIdleInterval, 2*time.Second)
	fill(&o.BackendExpire, 30*time.Second)
	fillInt(&o.UnreachableReporters, 2)
	fill(&o.UnreachableWindow, 5*time.Second)
	fill(&o.TombstoneTTL, 600*time.Second)
	fill(&o.DomainRebalanceInterval, time.Minute)
	fill(&o.DomainRebalanceCooldown, 10*time.Minute)
	fill(&o.DomainExpire, 900*time.Second)
	fill(&o.UserKickDelay, 2*time.Second)
	fillInt(&o.MaxParallelKicks, 100)
	fillInt(&o.MaxParallelMoves, 5)
	fill(&o.FlushProgramTimeout, 10*time.Second)
	fill(&o.UserKillTimeout, 15*time.Second)
	fill(&o.UserKillConfirmGrace, time.Second)
	// Each time bound and limit a test leaves unset is the config's default.
	for _, p := range []struct{ got, def reflect.Value }{
		{reflect.ValueOf(&o.Times).Elem(), reflect.ValueOf(testTimes())},
		{reflect.ValueOf(&o.Limits).Elem(), reflect.ValueOf(ConfigLimits(config.Defaults()))},
	} {
		for i := range p.got.NumField() {
			if p.got.Field(i).Int() == 0 {
				p.got.Field(i).Set(p.def.Field(i))
			}
		}
	}
	return o
}

// testTimes are the director's time bounds from the config's defaults.
func testTimes() Times { return ConfigTimes(config.Defaults()) }
