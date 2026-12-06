package mailops

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// The cost of one ACL write under user_key: password in an account of 1000
// folders (reviewer, 2026-12-06): the write lists the folders, finds those
// whose rights the written ACL decides, and syncs their key copies. A leaf
// decides one folder; INBOX under acl.defaults_from_inbox decides them all.
// Run with YARILO_MEASURE=1; it prints and asserts nothing.
func TestMeasureAnACLWriteInAThousandFolders(t *testing.T) {
	if os.Getenv("YARILO_MEASURE") == "" {
		t.Skip("a measurement: YARILO_MEASURE=1")
	}
	for _, keyed := range []bool{false, true} {
		s := newShareRig(t, keyedDrivers[0], "password")
		s.fromInbox = true
		s.withKey("bob")
		alice, ao := s.open("alice", "alice")
		for i := range 1000 {
			f := fmt.Sprintf("F%04d", i)
			if err := alice.Store().Create(f); err != nil {
				t.Fatal(err)
			}
			if keyed {
				if err := ao.EnsureFolderKey(alice, f); err != nil {
					t.Fatal(err)
				}
			}
		}
		st := s.acl(alice, ao)
		timed := func(what, folder, rights string) {
			start := time.Now()
			if err := setACL(t, st, folder, "user=bob "+rights+"\n"); err != nil {
				t.Fatal(err)
			}
			t.Logf("keyed=%v %s: %v", keyed, what, time.Since(start).Round(100*time.Microsecond))
		}
		timed("leaf, first grant", "F0500", "lr")
		timed("leaf, a later write", "F0500", "lrs")
		timed("INBOX deciding all, first grant", "INBOX", "lr")
		timed("INBOX deciding all, a later write", "INBOX", "lrs")
		timed("INBOX deciding all, revoke", "INBOX", "l")
	}
}
