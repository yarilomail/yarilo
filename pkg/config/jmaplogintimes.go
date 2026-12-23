package config

import "fmt"

// checkJMAPLoginTimes refuses reconnect windows that outlast what bounds them;
// each rule names both keys.
func checkJMAPLoginTimes(c *Config) error {
	j := c.JMAPLoginService
	switch {
	case j.BackendRetryWindow >= j.HTTPTimeout:
		return fmt.Errorf("config: jmap_login_service.backend_retry_window %d must stay below jmap_login_service.http_timeout %d, or a retried request has no time left to be answered",
			j.BackendRetryWindow, j.HTTPTimeout)
	case c.Protocol.JMAP.WebSocketTimeout > 0 && j.PushReconnectWindow > c.Protocol.JMAP.WebSocketTimeout:
		return fmt.Errorf("config: jmap_login_service.push_reconnect_window %d must not exceed protocol.jmap.jmap_websocket_timeout %d, or a held client is closed as silent while it waits",
			j.PushReconnectWindow, c.Protocol.JMAP.WebSocketTimeout)
	}
	return nil
}
