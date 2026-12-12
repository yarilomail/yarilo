package imap_test

import (
	"testing"

	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// An auto mailbox keeps one UIDVALIDITY from the first time a client sees it,
// before anything is stored in it, through its first message and into a new
// session.
func TestAnAutoMailboxKeepsItsUIDValidityOnceItHoldsMail(t *testing.T) {
	st := startAutoStand(t, autoArchive, nil)
	c := st.login(t)

	items, err := c.List("", "*", &imap.ListOptions{
		ReturnStatus: &imap.StatusOptions{UIDValidity: true},
	}).Collect()
	if err != nil {
		t.Fatalf("LIST RETURN (STATUS): %v", err)
	}
	var before uint32
	for _, it := range items {
		if it.Mailbox == "Archive2" && it.Status != nil {
			before = it.Status.UIDValidity
		}
	}
	if before == 0 {
		t.Fatal("LIST RETURN (STATUS) gave Archive2 no UIDVALIDITY")
	}

	appendWithFlags(t, c, "Archive2", []byte(testMsg))
	after := statusUIDValidity(t, c, "Archive2")
	again := statusUIDValidity(t, st.login(t), "Archive2")
	if after != before || again != before {
		t.Fatalf("Archive2 UIDVALIDITY: listed %d, after the first message %d, next session %d", before, after, again)
	}
}

// CREATE of an auto mailbox that holds nothing yet succeeds, as when the
// folder is only configured: a client that lists first and then creates its
// folder sees OK, not ALREADYEXISTS, and the folder keeps its identity.
func TestCreateOfAnAutoMailboxThatHoldsNothingIsOK(t *testing.T) {
	for _, listFirst := range []bool{false, true} {
		name := "create first"
		if listFirst {
			name = "list, then create"
		}
		t.Run(name, func(t *testing.T) {
			st := startAutoStand(t, autoArchive, nil)
			c := st.login(t)
			if listFirst {
				if _, ok := listed(t, c, nil)["Archive2"]; !ok {
					t.Fatal("LIST does not show Archive2")
				}
			}
			if err := c.Create("Archive2", nil).Wait(); err != nil {
				t.Fatalf("CREATE Archive2: %v", err)
			}
			if _, ok := listed(t, c, nil)["Archive2"]; !ok {
				t.Fatal("Archive2 not listed after CREATE")
			}
		})
	}
}

func statusUIDValidity(t *testing.T, c *imapclient.Client, name string) uint32 {
	t.Helper()
	d, err := c.Status(name, &imap.StatusOptions{UIDValidity: true}).Wait()
	if err != nil {
		t.Fatalf("STATUS %s: %v", name, err)
	}
	return d.UIDValidity
}
