// Package backendsock sets up a login pod's socket to a backend, so a backend
// that is gone or stops reading is found.
package backendsock

import (
	"net"
	"syscall"
	"time"
)

// Dialer sets userTimeout as TCP_USER_TIMEOUT (where the system has it) and
// as the keepalive pace (#2988); 0 is the plain dialer.
func Dialer(userTimeout time.Duration) *net.Dialer {
	if userTimeout <= 0 {
		return &net.Dialer{}
	}
	ut := userTimeout
	return &net.Dialer{
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: ut, Interval: ut},
		Control: func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) { serr = setUserTimeout(fd, ut) }); err != nil {
				return err
			}
			return serr
		},
	}
}
