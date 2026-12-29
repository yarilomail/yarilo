package imap_test

import (
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	"github.com/yarilomail/yarilo/v2/internal/fts/language"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// guidFTS answers a search with the folder's messages only for a folder
// whose GUID it indexed: a folder that lost its identity in a rename finds
// nothing, as the real index, keyed by GUID, would.
type guidFTS struct {
	fakeFTS
	gmu     sync.Mutex
	indexed map[string]uint32
}

func (g *guidFTS) Index(user string, m fts.MailboxRef, maxUID uint32, n int) error {
	g.gmu.Lock()
	if g.indexed == nil {
		g.indexed = map[string]uint32{}
	}
	g.indexed[m.GUID] = maxUID
	g.gmu.Unlock()
	return g.fakeFTS.Index(user, m, maxUID, n)
}

func (g *guidFTS) Lookup(_ string, m fts.MailboxRef, _ fts.Query) (fts.Result, error) {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	if max, ok := g.indexed[m.GUID]; ok && max > 0 {
		return fts.Result{Definite: []uint32{max}}, nil
	}
	return fts.Result{}, nil
}

func (g *guidFTS) Status(_ string, m fts.MailboxRef) (fts.Status, error) {
	g.gmu.Lock()
	defer g.gmu.Unlock()
	return fts.Status{LastUID: g.indexed[m.GUID], Checksum: 1, Job: fts.JobRunning}, nil
}

// renameServer is one store with ACL, METADATA and FTS on, and a dial for as
// many sessions of the user as a test needs.
func renameServer(t *testing.T, mb mailbox.MailboxBackend) func() *imapclient.Client {
	t.Helper()
	md, err := dict.Open(dict.Config{Driver: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	set := language.DefaultSettings()
	chain, err := language.NewMultiChain([]string{set.Language}, set.Filters, nil, set.TokenMaxLen, set.AddressMaxLen, 0)
	if err != nil {
		t.Fatal(err)
	}
	opts := imapserver.Options{
		Mailbox:      mailbox.Validating(mb, mailbox.DefaultNameRules()),
		Index:        file.New(),
		Resolver:     &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"},
		AuthRelay:    authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"}),
		MetadataDict: md,
		ACLEnabled:   true,
		Locker:       lockstest.Server(t)(),
		FTS: imapserver.FTSOptions{Chain: chain, AddMissing: "body-search-only", Autoindex: true, SearchEnabled: true,
			Client: &guidFTS{fakeFTS: fakeFTS{lastUID: 0}}},
	}
	srv := imapserver.New(opts)
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	return func() *imapclient.Client {
		t.Helper()
		conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		c := imapclient.New(conn, nil)
		if err := c.WaitGreeting(); err != nil {
			t.Fatal(err)
		}
		if err := c.Login("user@test.com", "testpass").Wait(); err != nil {
			t.Fatal(err)
		}
		return c
	}
}

// told is what a session with folder selected answers once it was renamed
// under it: the error of its next command, or "" for none.
func told(t *testing.T, c *imapclient.Client) string {
	t.Helper()
	_, err := c.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Flags: true}).Collect()
	if err == nil {
		return ""
	}
	return err.Error()
}

// What is a child's besides its messages follows it when its parent is
// renamed, on every store, as it follows the folder itself: UIDVALIDITY and
// MAILBOXID, its ACL (and only it: a folder made later under the old name
// starts without), its METADATA, its full-text index, and a session that
// has it selected is told it is gone (#2929).
func TestARenamedParentTakesWhatIsTheChilds(t *testing.T) {
	for _, bf := range backends {
		t.Run(bf.name, func(t *testing.T) {
			dial := renameServer(t, bf.new(t))
			a, b := dial(), dial()
			for _, n := range []string{"Work", "Archive", "Archive.Old"} {
				if err := a.Create(n, nil).Wait(); err != nil {
					t.Fatalf("CREATE %s: %v", n, err)
				}
				appendMsg(t, a, n)
			}
			ids := func(name string) (uint32, string) {
				st, err := a.Status(name, &imap.StatusOptions{UIDValidity: true, MailboxID: true}).Wait()
				if err != nil {
					t.Fatalf("STATUS %s: %v", name, err)
				}
				return st.UIDValidity, st.MailboxID
			}
			uv, id := ids("Archive.Old")
			if err := a.SetACL("Archive.Old", "bob@test.com", imap.RightModificationReplace, imap.RightSet("lr")).Wait(); err != nil {
				t.Fatalf("SETACL: %v", err)
			}
			note := []byte("kept")
			if err := a.SetMetadata("Archive.Old", map[string]*[]byte{"/private/comment": &note}).Wait(); err != nil {
				t.Fatalf("SETMETADATA: %v", err)
			}
			if _, err := b.Select("Archive.Old", nil).Wait(); err != nil {
				t.Fatal(err)
			}
			// The same session told for the folder itself, to compare with.
			c := dial()
			if _, err := c.Select("Work", nil).Wait(); err != nil {
				t.Fatal(err)
			}

			if err := a.Rename("Archive", "Kept", nil).Wait(); err != nil {
				t.Fatalf("RENAME: %v", err)
			}
			if err := a.Rename("Work", "Play", nil).Wait(); err != nil {
				t.Fatalf("RENAME Work: %v", err)
			}

			if nuv, nid := ids("Kept.Old"); nuv != uv || nid != id {
				t.Errorf("Kept.Old has UIDVALIDITY %d MAILBOXID %s, Archive.Old had %d %s", nuv, nid, uv, id)
			}
			acl, err := a.GetACL("Kept.Old").Wait()
			if err != nil {
				t.Fatalf("GETACL Kept.Old: %v", err)
			}
			if string(acl.Rights["bob@test.com"]) != "lr" {
				t.Errorf("Kept.Old ACL %v, want bob lr", acl.Rights)
			}
			md, err := a.GetMetadata("Kept.Old", []string{"/private/comment"}, nil).Wait()
			if err != nil {
				t.Fatalf("GETMETADATA Kept.Old: %v", err)
			}
			if v := md.Entries["/private/comment"]; v == nil || string(*v) != "kept" {
				t.Errorf("Kept.Old METADATA %v, want the comment Archive.Old had", md.Entries)
			}
			if _, err := a.Select("Kept.Old", nil).Wait(); err != nil {
				t.Fatal(err)
			}
			found, err := a.UIDSearch(&imap.SearchCriteria{Body: []string{"anything"}}, nil).Wait()
			if err != nil {
				t.Fatalf("SEARCH BODY in Kept.Old: %v", err)
			}
			if len(found.AllUIDs()) != 1 {
				t.Errorf("SEARCH BODY in Kept.Old found %v, want its message", found.AllUIDs())
			}
			if err := a.Unselect().Wait(); err != nil {
				t.Fatal(err)
			}
			if err := a.Create("Archive.Old", nil).Wait(); err != nil {
				t.Fatalf("CREATE Archive.Old again: %v", err)
			}
			fresh, err := a.GetACL("Archive.Old").Wait()
			if err != nil {
				t.Fatalf("GETACL Archive.Old: %v", err)
			}
			if _, ok := fresh.Rights["bob@test.com"]; ok {
				t.Errorf("a folder made under the old name has the moved ACL %v", fresh.Rights)
			}

			child, self := told(t, b), told(t, c)
			if !strings.Contains(child, "NONEXISTENT") || !strings.Contains(self, "NONEXISTENT") {
				t.Errorf("selected child told %q, selected folder told %q: want NONEXISTENT for both", child, self)
			}
		})
	}
}

// RENAME a to a.b, the new name under the old one: the children listed
// before the rename are a's, and the new name is not one of them, so nothing
// is renamed twice. A store that cannot move a folder into its own subtree
// says NO and keeps it.
func TestRenameUnderItsOwnName(t *testing.T) {
	for _, bf := range backends {
		t.Run(bf.name, func(t *testing.T) {
			c := renameServer(t, bf.new(t))()
			for _, n := range []string{"Box", "Box.In"} {
				if err := c.Create(n, nil).Wait(); err != nil {
					t.Fatal(err)
				}
			}
			appendMsg(t, c, "Box.In")
			err := c.Rename("Box", "Box.X", nil).Wait()
			got := listedNamesUnder(t, c, "Box")
			if err != nil {
				t.Logf("RENAME Box Box.X: %v", err)
				readable(t, c, "Box.In", 1)
				return
			}
			if !slices.Equal(got, []string{"Box.X", "Box.X.In"}) {
				t.Errorf("after RENAME Box Box.X LIST is %v", got)
			}
			readable(t, c, "Box.X.In", 1)
		})
	}
}

func listedNamesUnder(t *testing.T, c *imapclient.Client, prefix string) []string {
	t.Helper()
	data, err := c.List("", prefix+"*", nil).Collect()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range data {
		if !slices.Contains(d.Attrs, imap.MailboxAttrNoSelect) {
			out = append(out, d.Mailbox)
		}
	}
	slices.Sort(out)
	return out
}
