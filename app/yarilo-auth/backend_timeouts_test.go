package main

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The two backend settings reach yarilo-auth as durations, each its own value.
func TestBackendTimeoutsComeFromTheConfig(t *testing.T) {
	for _, c := range []struct{ lookup, hold int }{{3, 5}, {2, 9}} {
		l, h := backendTimeouts(config.AuthCacheConfig{BackendLookupTimeout: c.lookup, BackendUnreachableHold: c.hold})
		if l != time.Duration(c.lookup)*time.Second || h != time.Duration(c.hold)*time.Second {
			t.Errorf("%+v: got lookup %v, hold %v", c, l, h)
		}
	}
}
