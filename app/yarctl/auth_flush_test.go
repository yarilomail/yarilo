package main

import (
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/authclient"
)

// yarctl auth cache flush exits non-zero when not every replica confirmed.
func TestFlushVerdict(t *testing.T) {
	for _, tc := range []struct {
		r    authclient.FlushResult
		fail bool
	}{
		{authclient.FlushResult{}, false},                                   // one replica, no count
		{authclient.FlushResult{Shared: true, Applied: 2, Known: 2}, false}, // all
		{authclient.FlushResult{Shared: true, Applied: 1, Known: 2}, true},  // one short
		{authclient.FlushResult{Shared: true, Applied: 1, Known: 1, Reason: "redis down"}, true},
	} {
		if err := flushVerdict(tc.r); (err != nil) != tc.fail {
			t.Errorf("%+v: %v, want fail=%v", tc.r, err, tc.fail)
		}
	}
}
