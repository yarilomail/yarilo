package main

import (
	"context"
	"testing"
	"time"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// stalledLocker never grants a lock: a request ends when its context does.
type stalledLocker struct{ lockstest.Timing }

func (s *stalledLocker) Lock(ctx context.Context, _, _ string, _ time.Duration) (locks.Lock, error) {
	<-ctx.Done()
	return locks.Lock{}, ctx.Err()
}

// The thread backfill takes the thread lock for threading_lock_ttl and gives
// up on an account after threading_backfill_timeout.
func TestTheBackfillTakesTheConfiguredTimes(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) {
		lt.ThreadTTL = 7 * time.Second
		lt.ThreadBackfillTimeout = 300 * time.Millisecond
	})
	root := t.TempDir()
	info := seedAccount(t, root, "alice@example.com")
	resolver := &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}
	resolveUser := func(u string) (*mailbox.UserInfo, error) { return resolver.UserInfo(u, "") }
	run := func(l locks.Locker) error {
		var st threadStats
		return threadUser(maildir.New(), nil, fileindex.New(), resolveUser, l, backfillOpts(root, false), info.Username, &st)
	}
	lockstest.CheckTimes(t, locks.ThreadsKey(info.Username), 7*time.Second, 0, run)

	start := time.Now()
	err := run(&stalledLocker{})
	if took := time.Since(start); err == nil || took < 150*time.Millisecond || took > 2*time.Second {
		t.Errorf("thread lock never granted: %v after %v, want given up after about the configured 300ms", err, took)
	}
}
