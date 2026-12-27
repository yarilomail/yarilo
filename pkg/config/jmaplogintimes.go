package config

import "fmt"

// checkJMAPLoginTimes refuses reconnect windows that outlast what bounds them;
// each rule names both keys. The window rules hold only while
// protocol.jmap.session_survival.enabled is true.
func checkJMAPLoginTimes(c *Config) error {
	j := c.JMAPLoginService
	directed := j.BackendAddr == "" && j.DirectorAddr != ""
	ut := j.BackendUserTimeout
	on := c.Protocol.JMAP.SessionSurvival.Enabled
	retry := j.BackendRetryWindow
	if !on {
		retry = 0
	}
	switch {
	case j.BackendResponseHeaderTimeout >= j.HTTPTimeout:
		return fmt.Errorf("config: jmap_login_service.backend_response_header_timeout %d must stay below jmap_login_service.http_timeout %d, or the 502 for a backend that did not answer comes after the client connection is closed",
			j.BackendResponseHeaderTimeout, j.HTTPTimeout)
	case ut > 0 && ut >= j.BackendResponseHeaderTimeout:
		return fmt.Errorf("config: jmap_login_service.backend_user_timeout %d must stay below jmap_login_service.backend_response_header_timeout %d, or a gone backend is waited on until the header timeout",
			ut, j.BackendResponseHeaderTimeout)
	case ut > 0 && 2*ut >= j.HTTPTimeout:
		return fmt.Errorf("config: twice jmap_login_service.backend_user_timeout %d must stay below jmap_login_service.http_timeout %d, or the 502 for a backend gone after taking a request comes after the client connection is closed",
			ut, j.HTTPTimeout)
	case ut > 0 && retry > 0 && j.BackendDialTimeout+ut >= retry:
		return fmt.Errorf("config: jmap_login_service.backend_dial_timeout %d plus jmap_login_service.backend_user_timeout %d must stay below jmap_login_service.backend_retry_window %d, or a request on a connection to a gone backend has no retry left",
			j.BackendDialTimeout, ut, j.BackendRetryWindow)
	case retry > 0 && j.BackendDialTimeout >= retry:
		return fmt.Errorf("config: jmap_login_service.backend_dial_timeout %d must stay below jmap_login_service.backend_retry_window %d, or one connect to a crashed pod uses up the window",
			j.BackendDialTimeout, j.BackendRetryWindow)
	case retry > 0 && directed && c.DirectorService.BackendExpire >= retry:
		return fmt.Errorf("config: director_service.backend_expire %d must stay below jmap_login_service.backend_retry_window %d, or the director still names a crashed pod when the retries end",
			c.DirectorService.BackendExpire, j.BackendRetryWindow)
	case j.PushBackendSilence <= j.PushBackendPing:
		return fmt.Errorf("config: jmap_login_service.push_backend_silence %d must be above jmap_login_service.push_backend_ping %d, or a live backend leg is taken as lost between two pings",
			j.PushBackendSilence, j.PushBackendPing)
	case on && j.BackendRetryWindow >= j.HTTPTimeout:
		return fmt.Errorf("config: jmap_login_service.backend_retry_window %d must stay below jmap_login_service.http_timeout %d, or a retried request has no time left to be answered",
			j.BackendRetryWindow, j.HTTPTimeout)
	case on && c.Protocol.JMAP.WebSocketTimeout > 0 && j.PushReconnectWindow > c.Protocol.JMAP.WebSocketTimeout:
		return fmt.Errorf("config: jmap_login_service.push_reconnect_window %d must not exceed protocol.jmap.jmap_websocket_timeout %d, or a held client is closed as silent while it waits",
			j.PushReconnectWindow, c.Protocol.JMAP.WebSocketTimeout)
	}
	return nil
}
