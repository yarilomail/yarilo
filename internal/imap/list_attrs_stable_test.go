package imap_test

import (
	"slices"
	"testing"

	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// LIST attributes of an unchanged account are the same in two runs of the
// server: nothing in them (\Marked, \Unmarked or any other) comes from state
// that a restart rebuilds differently.
func TestListAttributesAreTheSameAcrossTwoRuns(t *testing.T) {
	dir := t.TempDir()
	c := startTestServerIn(t, dir)
	if err := c.Login("user@test.com", "testpass").Wait(); err != nil {
		t.Fatal(err)
	}
	if err := c.Create("Work", nil).Wait(); err != nil {
		t.Fatal(err)
	}
	appendMsg(t, c, "Work")
	appendMsg(t, c, "INBOX")
	first := listAttrs(t, c)
	again := listAttrs(t, c)

	c2 := startTestServerIn(t, dir)
	if err := c2.Login("user@test.com", "testpass").Wait(); err != nil {
		t.Fatal(err)
	}
	second := listAttrs(t, c2)
	for name, attrs := range first {
		if !slices.Equal(attrs, again[name]) || !slices.Equal(attrs, second[name]) {
			t.Errorf("%s: attributes %v, same session again %v, next run %v", name, attrs, again[name], second[name])
		}
	}
	if len(second) != len(first) {
		t.Errorf("listed %d folders, next run %d", len(first), len(second))
	}
}

func listAttrs(t *testing.T, c *imapclient.Client) map[string][]imap.MailboxAttr {
	t.Helper()
	out := map[string][]imap.MailboxAttr{}
	for name, it := range listed(t, c, nil) {
		a := slices.Clone(it.Attrs)
		slices.Sort(a)
		out[name] = a
	}
	return out
}
