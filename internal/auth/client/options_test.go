package client

import (
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// testOptions are the defaults of the auth_client settings.
var testOptions = OptionsFrom(config.Defaults().AuthClient)

// optsWith fills the fields o leaves zero from testOptions.
func optsWith(o Options) Options {
	d := testOptions
	for _, f := range []struct{ got, def *time.Duration }{
		{&o.RequestTimeout, &d.RequestTimeout}, {&o.DialTimeout, &d.DialTimeout},
		{&o.WriteTimeout, &d.WriteTimeout}, {&o.VerifyTimeout, &d.VerifyTimeout},
		{&o.KeepAliveIdle, &d.KeepAliveIdle}, {&o.KeepAliveInterval, &d.KeepAliveInterval},
		{&o.ReconnectBackoffMin, &d.ReconnectBackoffMin}, {&o.ReconnectBackoffMax, &d.ReconnectBackoffMax},
		{&o.StartupBackoffMin, &d.StartupBackoffMin}, {&o.StartupBackoffMax, &d.StartupBackoffMax},
	} {
		if *f.got == 0 {
			*f.got = *f.def
		}
	}
	if o.KeepAliveCount == 0 {
		o.KeepAliveCount = d.KeepAliveCount
	}
	return o
}
