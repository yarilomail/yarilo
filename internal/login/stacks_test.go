package login

import (
	"bytes"
	"runtime"
)

// waitsIn says some goroutine sits in fn, waiting in wait. The dump is read
// whole: goroutines that earlier tests left would push it past a fixed buffer
// and hide the one looked for (#3084).
func waitsIn(fn, wait string) bool {
	for _, g := range bytes.Split(allStacks(), []byte("\n\n")) {
		if bytes.Contains(g, []byte(fn)) && bytes.Contains(g, []byte(wait)) {
			return true
		}
	}
	return false
}

// allStacks is every goroutine's stack, the dump read whole.
func allStacks() []byte {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return buf[:n]
		}
		buf = make([]byte, 2*len(buf))
	}
}

// stacksWith is the stacks of the goroutines that have fn in them.
func stacksWith(fn string) string {
	var out [][]byte
	for _, g := range bytes.Split(allStacks(), []byte("\n\n")) {
		if bytes.Contains(g, []byte(fn)) {
			out = append(out, g)
		}
	}
	return string(bytes.Join(out, []byte("\n\n")))
}
