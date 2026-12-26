//go:build !linux

package backendsock

import "time"

// setUserTimeout does nothing where TCP_USER_TIMEOUT does not exist, as on
// FreeBSD: there the keepalive alone bounds a backend gone while waited on.
func setUserTimeout(uintptr, time.Duration) error { return nil }
