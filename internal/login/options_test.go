package login

import (
	"time"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// testOpts fills what a test leaves unset with the chart's values: the package
// substitutes nothing, the config and these tests do.
func testOpts(o Options) Options {
	if o.Timing == (Timing{}) {
		o.Timing = TimingFrom(config.Defaults().Login)
	}
	if o.ProxyTimeout == 0 {
		o.ProxyTimeout = time.Duration(config.Defaults().Login.LoginProxyTimeout) * time.Second
	}
	if o.GreetingTimeout == 0 {
		o.GreetingTimeout = time.Duration(config.Defaults().Login.LoginGreetingTimeout) * time.Second
	}
	if o.AuthClient == (authclient.Options{}) {
		o.AuthClient = authclient.OptionsFrom(config.Defaults().AuthClient)
	}
	if o.TransientRetryBackoff == 0 {
		o.TransientRetryBackoff = time.Duration(config.Defaults().Login.TransientRetryBackoffMs) * time.Millisecond
	}
	if o.AuthMaxAttempts == 0 {
		o.AuthMaxAttempts = 3
	}
	if o.WardenConns == 0 {
		o.WardenConns = 4
	}
	if o.DirectorDialTimeout == 0 {
		o.DirectorDialTimeout = time.Duration(config.Defaults().DirectorService.PeerDialTimeout) * time.Second
	}
	if o.SieveMaxInvalidCmds == 0 {
		o.SieveMaxInvalidCmds = 3
	}
	if o.LookupHoldMax == 0 {
		o.LookupHoldMax = 20
	}
	if o.LookupHoldBackoff == 0 {
		o.LookupHoldBackoff = 150 * time.Millisecond
	}
	if o.SessionSyncInterval == 0 {
		o.SessionSyncInterval = 30 * time.Second
	}
	if o.ProxyTimeout == 0 {
		o.ProxyTimeout = 30 * time.Second
	}
	if o.HAProxyTimeout == 0 {
		o.HAProxyTimeout = 3 * time.Second
	}
	return o
}
