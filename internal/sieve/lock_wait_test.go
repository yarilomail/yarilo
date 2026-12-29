package sieve

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// hold takes the Sieve scripts lock of homeDir as another session would, and
// releases it after release, or at the test's end when release is 0.
func hold(t *testing.T, l locks.Locker, homeDir string, release time.Duration) {
	t.Helper()
	held, done := make(chan struct{}), make(chan struct{})
	ctx := locks.WithID(context.Background(), "other-session")
	go func() {
		_ = withSieveLock(ctx, l, "alice", "sieve-scripts:"+homeDir, func(context.Context) error {
			close(held)
			if release > 0 {
				<-time.After(release)
				return nil
			}
			<-done
			return nil
		})
	}()
	<-held
	t.Cleanup(func() { close(done) })
}

// A write while another session of the user holds the lock waits for it, up
// to sieve_scripts_lock_wait; past it, or with 0, the lock's refusal comes
// back (#3081).
func TestASieveWriteWaitsForTheOtherSessionsLock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wait    time.Duration
		release time.Duration
		wantErr error
		minTook time.Duration
	}{
		{"released within the wait", 3 * time.Second, 300 * time.Millisecond, nil, 250 * time.Millisecond},
		{"held past the wait", 400 * time.Millisecond, 0, locks.ErrUnavailable, 350 * time.Millisecond},
		{"no wait", 0, 0, locks.ErrBusy, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lt := locktimes.Defaults()
			lt.SieveScriptsWait = tc.wait
			locktimes.Set(lt)
			t.Cleanup(func() { locktimes.Set(locktimes.Defaults()) })
			dial := lockstest.Server(t)
			home := t.TempDir()
			hold(t, dial(), home, tc.release)
			store := &FsScriptStore{DefaultName: FallbackDefaultName, Locker: dial()}
			t0 := time.Now()
			err := store.SaveScript(locks.WithID(context.Background(), "this-session"), "alice", home, "a", []byte("keep;\r\n"))
			took := time.Since(t0)
			if (tc.wantErr == nil) != (err == nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("SaveScript: %v, want %v", err, tc.wantErr)
			}
			if took < tc.minTook {
				t.Errorf("SaveScript took %v, want at least %v: it did not wait", took, tc.minTook)
			}
			if tc.wait == 0 && took > time.Second {
				t.Errorf("SaveScript with no wait took %v", took)
			}
		})
	}
}
