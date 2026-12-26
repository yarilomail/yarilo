// Package backendsock sets up the socket of a login pod's leg to a backend,
// so a backend that is gone or stops reading is found: the leg of a JMAP
// request or push stream, and the leg of an IMAP session.
package backendsock

import (
	"net"
	"syscall"
	"time"
)

// Dialer bounds a backend that is gone or stops reading: data unacknowledged
// or not taken for userTimeout drops the connection (TCP_USER_TIMEOUT, where
// the system has it), and keepalive at the same pace finds one gone while the
// leg is idle (#2988). 0 is the plain dialer, with the kernel's own bounds and
// Go's keepalive.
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
