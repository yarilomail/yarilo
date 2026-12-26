//go:build !linux

package main

import (
	"fmt"
	"runtime"
)

func setUserTimeout(uintptr, int) error {
	return fmt.Errorf("TCP_USER_TIMEOUT: not supported on %s", runtime.GOOS)
}
