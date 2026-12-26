package lmtplogin

import (
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// testOpts fills what a test leaves unset with the chart's values: the package
// substitutes nothing, the config and these tests do.
func testOpts(o Options) Options {
	if o.AuthMasterClient == (authclient.Settings{}) {
		o.AuthMasterClient = authclient.SettingsFrom(config.Defaults().AuthClient)
	}
	if o.ProxyTimeout == 0 {
		o.ProxyTimeout = 125 * time.Second
	}
	if o.HAProxyTimeout == 0 {
		o.HAProxyTimeout = 3 * time.Second
	}
	if o.DirectorDialTimeout == 0 {
		o.DirectorDialTimeout = time.Duration(config.Defaults().DirectorService.PeerDialTimeout) * time.Second
	}
	return o
}
