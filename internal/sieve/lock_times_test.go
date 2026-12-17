package sieve

import (
	"context"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// The script lock takes sieve.sieve_scripts_lock_ttl.
func TestTheScriptLockTakesTheConfiguredLease(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.SieveScriptsTTL = 7 * time.Second })
	ctx := locks.WithID(context.Background(), "test")
	lockstest.CheckTimes(t, "sieve-scripts:", 7*time.Second, 0, func(l locks.Locker) error {
		ss := &FsScriptStore{Locker: l}
		return ss.withLock(ctx, "u", t.TempDir(), func(context.Context) error { return nil })
	})
}
