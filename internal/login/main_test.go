package login

import (
	"bytes"
	"fmt"
	"os"
	"testing"
	"time"
)

// TestMain fails the package when a goroutine of this module outlives every
// test: a leftover runs among the next test's, and a repeated run (-count)
// found the wrong goroutine by its stack (#3084).
func TestMain(m *testing.M) {
	code := m.Run()
	plainClose()
	if code == 0 {
		if left := leftGoroutines(5 * time.Second); left != "" {
			fmt.Fprintf(os.Stderr, "goroutines left after the tests:\n%s\n", left)
			code = 1
		}
	}
	os.Exit(code)
}

// leftGoroutines waits up to limit for the goroutines with a frame of this
// module, other than this one, to end, and returns their stacks if any stay.
func leftGoroutines(limit time.Duration) string {
	deadline := time.Now().Add(limit)
	for {
		var left [][]byte
		for _, g := range bytes.Split(allStacks(), []byte("\n\n")) {
			if bytes.Contains(g, []byte("github.com/yarilomail/yarilo/v2/")) && !bytes.Contains(g, []byte("login.leftGoroutines")) {
				left = append(left, g)
			}
		}
		if len(left) == 0 {
			return ""
		}
		if time.Now().After(deadline) {
			return string(bytes.Join(left, []byte("\n\n")))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
