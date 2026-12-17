package authclient

import (
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// testSettings are the defaults of the auth_client settings.
var testSettings = SettingsFrom(config.Defaults().AuthClient)

// probeAfter is testSettings with the given probe threshold.
func probeAfter(d time.Duration) Settings {
	s := testSettings
	s.ProbeAfter = d
	return s
}
