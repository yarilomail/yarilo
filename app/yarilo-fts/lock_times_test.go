package main

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// An index pass takes fts.fts_index_lock_ttl and waits fts_index_lock_wait.
func TestAnIndexPassTakesTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.FTSIndexTTL = 7 * time.Second
		lt.FTSIndexWait = 400 * time.Millisecond
	})
	const user = "u1@example.com"
	lockstest.CheckTimes(t, locks.FTSKey(user, ""), 7*time.Second, 400*time.Millisecond, func(l locks.Locker) error {
		return lockMailbox(l)(user, "", func() error { return nil })
	})
}
