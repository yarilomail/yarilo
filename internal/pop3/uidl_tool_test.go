package pop3

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	fileindex "github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// sessionUIDLs is what a POP3 session answers to UIDL, in listing order.
func sessionUIDLs(t *testing.T, opts Options) []string {
	t.Helper()
	c, br := newPOP3Session(t, opts)
	defer c.Close() //nolint:errcheck
	login(t, c, br, "u@x", "p")
	send(t, c, "UIDL")
	if l := readline(t, br); !strings.HasPrefix(l, "+OK") {
		t.Fatalf("UIDL: %q", l)
	}
	var out []string
	for _, l := range readUntilDot(t, br) {
		parts := strings.Fields(l)
		if len(parts) != 2 {
			t.Fatalf("UIDL line %q", l)
		}
		out = append(out, parts[1])
	}
	send(t, c, "QUIT")
	readline(t, br)
	return out
}

// toolUIDLs is InboxUIDLs over the same home, in uid order, as POP3 lists.
func toolUIDLs(t *testing.T, home string, set UIDLSettings) []string {
	t.Helper()
	info := &mailbox.UserInfo{Username: "u@x", Home: home, Driver: "maildir"}
	store := maildir.New().OpenUser(info)
	defer store.Close() //nolint:errcheck
	idx := fileindex.New().OpenUser(info)
	defer idx.Close() //nolint:errcheck
	got, err := InboxUIDLs(mailboxbase.Open(store, idx), set)
	if err != nil {
		t.Fatal(err)
	}
	uids := make([]uint32, 0, len(got))
	for u := range got {
		uids = append(uids, u)
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	out := make([]string, len(uids))
	for i, u := range uids {
		out[i] = got[u]
	}
	return out
}

// A tool reading a message's UIDL gets what the POP3 session answers, under
// each setting the session reads: the format, repeats renamed, and UIDLs an
// earlier session saved under another format.
func TestInboxUIDLsAnswerAsTheSessionDoes(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(o *Options)
	}{
		{"uid and validity", func(o *Options) { o.UIDLFormat = "%u.%v" }},
		{"guid", func(o *Options) { o.UIDLFormat = "%g" }},
		{"name on disk", func(o *Options) { o.UIDLFormat = "%f" }},
		{"padded", func(o *Options) { o.UIDLFormat = "%08Xu%08Xv" }},
		{"repeats renamed", func(o *Options) { o.UIDLFormat = "same"; o.UIDLDuplicates = "rename" }},
		{"repeats kept", func(o *Options) { o.UIDLFormat = "same"; o.UIDLDuplicates = "allow" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, cur := maildirStandN(t, tc.set, 3)
			home := filepath.Dir(filepath.Dir(cur))
			want := sessionUIDLs(t, opts)
			got := toolUIDLs(t, home, opts.uidlSettings())
			if fmt.Sprint(got) != fmt.Sprint(want) || len(want) != 3 {
				t.Fatalf("the tool reads %v, the session answers %v", got, want)
			}
		})
	}

	t.Run("saved by an earlier session", func(t *testing.T) {
		opts, cur := maildirStandN(t, func(o *Options) { o.UIDLFormat = "%g"; o.SaveUIDL = true }, 3)
		home := filepath.Dir(filepath.Dir(cur))
		first := sessionUIDLs(t, opts)
		opts.UIDLFormat = "%u.%v"
		want := sessionUIDLs(t, opts)
		got := toolUIDLs(t, home, opts.uidlSettings())
		if fmt.Sprint(want) != fmt.Sprint(first) {
			t.Fatalf("setup: the second session answered %v, not the saved %v", want, first)
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("the tool reads %v, the session answers the saved %v", got, want)
		}
	})
}
