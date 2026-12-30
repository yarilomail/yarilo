package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locks"
)

// An EXPUNGE takes the user's index only if it is free now: a held index
// answers busy at once, named, and a free one runs under the "fts-expunge"
// site (#3092). Real service.
func TestAnExpungeTriesTheIndexOnce(t *testing.T) {
	rows := []struct {
		name     string
		held     bool
		wantBusy bool
	}{
		{"free index", false, false},
		{"held index", true, true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			dial := ftsLockService(t)
			const user = "u3@example.com"
			if r.held {
				holder := dial()
				if _, err := holder.Lock(locks.WithSite(context.Background(), "other"),
					locks.FTSKey(user, ""), locks.Owner(user, "holder"), time.Minute); err != nil {
					t.Fatalf("the foreign hold was not taken: %v", err)
				}
			}
			site := ""
			start := time.Now()
			err := tryLockMailbox(dial())(user, "", func() error {
				lk, lerr := dial().Lock(locks.WithSite(context.Background(), "read"),
					locks.FTSKey(user, ""), locks.Owner(user, "reader"), time.Minute)
				if errors.Is(lerr, locks.ErrBusy) {
					site = lk.Site
				}
				return nil
			})
			if took := time.Since(start); took > time.Second {
				t.Errorf("the try took %v, want an answer at once", took)
			}
			if got := errors.Is(err, locks.ErrBusy); got != r.wantBusy {
				t.Fatalf("err %v, busy %v; want busy %v", err, got, r.wantBusy)
			}
			if r.wantBusy {
				if want := "fts: lock " + locks.FTSKey(user, ""); err == nil || len(err.Error()) < len(want) || err.Error()[:len(want)] != want {
					t.Errorf("err %q does not name the key %q", err, want)
				}
				return
			}
			if site != "fts-expunge" {
				t.Errorf("an EXPUNGE holds the index as %q, want \"fts-expunge\"", site)
			}
		})
	}
	if tryLockMailbox(nil) != nil {
		t.Error("no locker gives a try, want none so the service takes its own default")
	}
}
