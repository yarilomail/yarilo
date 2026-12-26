// Package locktimestest lets a test run with lock times of its own.
package locktimestest

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// With changes the process's lock times for the test and puts them back after
// it. Not for parallel tests: the times are the process's.
func With(t testing.TB, change func(*locktimes.Times)) {
	t.Helper()
	prev := locktimes.Get()
	next := prev
	change(&next)
	locktimes.Set(next)
	t.Cleanup(func() { locktimes.Set(prev) })
}
