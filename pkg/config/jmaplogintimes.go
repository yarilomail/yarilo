package config

import "fmt"

// checkJMAPLoginTimes refuses reconnect windows that outlast what bounds them;
// each rule names both keys.
func checkJMAPLoginTimes(c *Config) error {
	j := c.JMAPLoginService
	directed := j.BackendAddr == "" && j.DirectorAddr != ""
	switch {
	case j.BackendRetryWindow > 0 && j.BackendDialTimeout >= j.BackendRetryWindow:
		return fmt.Errorf("config: jmap_login_service.backend_dial_timeout %d must stay below jmap_login_service.backend_retry_window %d, or one connect to a crashed pod uses up the window",
			j.BackendDialTimeout, j.BackendRetryWindow)
	case j.BackendRetryWindow > 0 && directed && c.DirectorService.BackendExpire >= j.BackendRetryWindow:
		return fmt.Errorf("config: director_service.backend_expire %d must stay below jmap_login_service.backend_retry_window %d, or the director still names a crashed pod when the retries end",
			c.DirectorService.BackendExpire, j.BackendRetryWindow)
	case j.PushBackendSilence <= j.PushBackendPing:
		return fmt.Errorf("config: jmap_login_service.push_backend_silence %d must be above jmap_login_service.push_backend_ping %d, or a live backend leg is taken as lost between two pings",
			j.PushBackendSilence, j.PushBackendPing)
	case j.BackendRetryWindow >= j.HTTPTimeout:
		return fmt.Errorf("config: jmap_login_service.backend_retry_window %d must stay below jmap_login_service.http_timeout %d, or a retried request has no time left to be answered",
			j.BackendRetryWindow, j.HTTPTimeout)
	case c.Protocol.JMAP.WebSocketTimeout > 0 && j.PushReconnectWindow > c.Protocol.JMAP.WebSocketTimeout:
		return fmt.Errorf("config: jmap_login_service.push_reconnect_window %d must not exceed protocol.jmap.jmap_websocket_timeout %d, or a held client is closed as silent while it waits",
			j.PushReconnectWindow, c.Protocol.JMAP.WebSocketTimeout)
	}
	return nil
}
