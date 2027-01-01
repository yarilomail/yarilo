package maildir

import (
	"strings"
	"testing"
	"time"
)

// A list lock refused while this process holds it names the holding site and
// how long it has held (reviewer, 2026-12-07): the refusal says where to look.
func TestARefusedListLockNamesItsHolder(t *testing.T) {
	defer SetUIDListLockWait(200 * time.Millisecond)()
	home, box, _, _ := windowFolder(t)
	other, _ := openWindowUser(t, home)
	release, err := box.holdList("INBOX", lockSiteExpunge)
	if err != nil {
		t.Fatal(err)
	}
	// The refusal comes after the 200 ms wait, so the hold is at least that old.
	_, err = other.holdList("INBOX", lockSiteSave)
	if err == nil {
		release()
		t.Fatal("a second hold was granted")
	}
	msg := err.Error()
	release()
	if !strings.Contains(msg, "held in this process by "+lockSiteExpunge+" for ") {
		t.Fatalf("the refusal does not name the holder: %s", msg)
	}
	i := strings.LastIndex(msg, " for ")
	d, perr := time.ParseDuration(msg[i+5:])
	if perr != nil || d < 200*time.Millisecond {
		t.Fatalf("the refusal's hold time %q (%v), want at least the wait", msg[i+5:], perr)
	}
	if _, ok := listHolders.Load(box.uidListPath("INBOX")); ok {
		t.Fatal("a released list still names a holder")
	}
	r2, err := other.holdList("INBOX", lockSiteSave)
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	r2()
}
