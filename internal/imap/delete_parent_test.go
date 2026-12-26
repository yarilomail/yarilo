package imap_test

import (
	"slices"
	"strings"
	"testing"

	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// listedNames is every name LIST answers, with \Noselect marked by a trailing "!".
func listedNames(t *testing.T, c *imapclient.Client) []string {
	t.Helper()
	data, err := c.List("", "*", nil).Collect()
	if err != nil {
		t.Fatalf("LIST: %v", err)
	}
	var out []string
	for _, d := range data {
		name := d.Mailbox
		// The folders the test made, and INBOX: the server's automatic ones
		// are not what it is about.
		if name != "INBOX" && !strings.HasPrefix(name, "Archive") && !strings.HasPrefix(name, "Kept") {
			continue
		}
		if slices.Contains(d.Attrs, imap.MailboxAttrNoSelect) {
			name += "!"
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// readable selects folder and reads every message's body: n of them, each
// whole.
func readable(t *testing.T, c *imapclient.Client, folder string, n int) {
	t.Helper()
	sel, err := c.Select(folder, nil).Wait()
	if err != nil {
		t.Fatalf("SELECT %s: %v", folder, err)
	}
	if int(sel.NumMessages) != n {
		t.Fatalf("%s holds %d messages, want %d", folder, sel.NumMessages, n)
	}
	if n == 0 {
		return
	}
	msgs, err := c.Fetch(imap.SeqSetNum(1, uint32(n)), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{{Peek: true}}}).Collect()
	if err != nil {
		t.Fatalf("FETCH in %s: %v", folder, err)
	}
	for _, m := range msgs {
		for _, b := range m.BodySection {
			if !strings.Contains(string(b.Bytes), "Subject:") {
				t.Fatalf("a message in %s reads %q", folder, b.Bytes)
			}
		}
	}
}

// DELETE of a folder with a child removes the folder's own messages only: it
// stays as a name that cannot be selected, the child stays listed with every
// message readable, and once the last child goes the parent goes with it
// (RFC 3501 6.3.4, #2929).
func TestDeleteOfAParentKeepsItsChildren(t *testing.T) {
	for _, bf := range backends {
		t.Run(bf.name, func(t *testing.T) {
			c := startServerWith(t, bf.new(t))
			for _, name := range []string{"Archive", "Archive.Old"} {
				if err := c.Create(name, nil).Wait(); err != nil {
					t.Fatalf("CREATE %s: %v", name, err)
				}
			}
			appendMsg(t, c, "Archive")
			appendMsg(t, c, "Archive.Old")
			appendMsg(t, c, "Archive.Old")

			if err := c.Delete("Archive").Wait(); err != nil {
				t.Fatalf("DELETE Archive: %v", err)
			}
			// maildir keeps no directory for a parent (Maildir++: every folder
			// is its own .name): the child stands alone, the name the parent
			// had is not listed.
			want := []string{"Archive!", "Archive.Old", "INBOX"}
			if bf.name == "maildir" {
				want = []string{"Archive.Old", "INBOX"}
			}
			if got := listedNames(t, c); !slices.Equal(got, want) {
				t.Fatalf("after DELETE Archive LIST is %v, want %v", got, want)
			}
			readable(t, c, "Archive.Old", 2)
			if _, err := c.Select("Archive", nil).Wait(); err == nil {
				t.Fatal("the deleted parent can still be selected")
			}
			// A second DELETE of the name its child keeps takes nothing of
			// the child's.
			_ = c.Delete("Archive").Wait()
			readable(t, c, "Archive.Old", 2)
			// Deleting the selected folder ends the session; leave it first.
			if err := c.Unselect().Wait(); err != nil {
				t.Fatalf("UNSELECT: %v", err)
			}

			if err := c.Delete("Archive.Old").Wait(); err != nil {
				t.Fatalf("DELETE Archive.Old: %v", err)
			}
			if got := listedNames(t, c); !slices.Equal(got, []string{"INBOX"}) {
				t.Errorf("after the last child went LIST is %v, want the parent gone too", got)
			}
		})
	}
}

// RENAME of a folder with a child takes the child along under the new name,
// every message readable (RFC 3501 6.3.5).
func TestRenameOfAParentTakesItsChildren(t *testing.T) {
	for _, bf := range backends {
		t.Run(bf.name, func(t *testing.T) {
			c := startServerWith(t, bf.new(t))
			for _, name := range []string{"Archive", "Archive.Old"} {
				if err := c.Create(name, nil).Wait(); err != nil {
					t.Fatalf("CREATE %s: %v", name, err)
				}
			}
			appendMsg(t, c, "Archive")
			appendMsg(t, c, "Archive.Old")
			appendMsg(t, c, "Archive.Old")

			if err := c.Rename("Archive", "Kept", nil).Wait(); err != nil {
				t.Fatalf("RENAME: %v", err)
			}
			if got := listedNames(t, c); !slices.Equal(got, []string{"INBOX", "Kept", "Kept.Old"}) {
				t.Fatalf("after RENAME LIST is %v", got)
			}
			readable(t, c, "Kept", 1)
			readable(t, c, "Kept.Old", 2)
		})
	}
}
