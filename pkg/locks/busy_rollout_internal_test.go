package locks

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// releaseBeforeHolderBusy is how the client of the release before #3092 read a
// BUSY frame, kept to prove that it still reads the longer one.
func releaseBeforeHolderBusy(resp []string) (owner, site string) {
	owner, site = "", SiteUnknown
	if len(resp) > 1 {
		owner = resp[1]
	}
	if len(resp) > 2 && resp[2] != "" {
		site = resp[2]
	}
	return owner, site
}

// Both rollout orders read the BUSY frame: the current client the new frame,
// the new client the frame of the current server.
func TestTheBusyFrameReadsInBothRolloutOrders(t *testing.T) {
	full := Holder{Owner: "yarilo-fts/7/u27@d00001.test/ab12", Site: "fts-index", Peer: "10.1.114.36:41000", Held: 1500 * time.Millisecond, HeldKnown: true}
	rows := []struct {
		name                              string
		frame                             []string
		wantCurrentOwner, wantCurrentSite string
		want                              Holder
	}{
		{"new server to both clients", busyFields(full),
			full.Owner, full.Site, full},
		{"current server to the new client", []string{respBusy, full.Owner, full.Site},
			full.Owner, full.Site, Holder{Owner: full.Owner, Site: full.Site}},
		{"new server with the age unknown", busyFields(Holder{Owner: full.Owner, Site: full.Site, Peer: full.Peer}),
			full.Owner, full.Site, Holder{Owner: full.Owner, Site: full.Site, Peer: full.Peer}},
		{"new server with nobody to name", busyFields(Holder{Site: SiteUnknown}),
			"", SiteUnknown, Holder{Site: SiteUnknown}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			owner, site := releaseBeforeHolderBusy(r.frame)
			if owner != r.wantCurrentOwner || site != r.wantCurrentSite {
				t.Errorf("current client read owner %q site %q, want %q %q", owner, site, r.wantCurrentOwner, r.wantCurrentSite)
			}
			if got := parseBusy(r.frame); got != r.want {
				t.Errorf("new client read %+v, want %+v", got, r.want)
			}
		})
	}
}

// A lock that the current server stored (resource|owner|kind|site) is named by
// the new one, with the address and the age unknown.
func TestALockStoredByTheCurrentServerIsNamedByTheNewOne(t *testing.T) {
	mr := miniredis.RunT(t)
	b := NewRedisBackend(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	t.Cleanup(func() { _ = b.Close() })
	const resource, owner = "fts:u27@d00001.test:", "yarilo-fts/7/u27@d00001.test/ab12"
	mustSet := func(k, v string) {
		if err := mr.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	mustSet(b.resKey(resource), "oldid")
	mustSet(b.resKey(resource)+":val", resource+"|"+owner+"|x|fts-index")
	mustSet(b.lockKey("oldid"), resource+"|"+owner+"|x|fts-index")
	want := Holder{Owner: owner, Site: "fts-index"}

	_, got, err := b.Acquire(context.Background(), resource, "imap/9/u27@d00001.test/cd34", "write", "", time.Minute)
	if err != ErrBusy || got != want {
		t.Errorf("acquire: %+v, %v; want %+v, ErrBusy", got, err, want)
	}
	if got, err := b.HolderOf(context.Background(), resource); err != nil || got != want {
		t.Errorf("holder: %+v, %v; want %+v", got, err, want)
	}
}
