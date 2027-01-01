package imap_test

import (
	"path/filepath"
	"strings"
	"testing"

	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
)

// A flag change told while an expunge is held: the snapshot in force keeps its
// modseq below the expunge, so the next backend rebuilds the same count and sends
// the held EXPUNGE at the next point it may, with no view_gap.
func TestAFlagChangeAboveAHeldExpungeResumes(t *testing.T) {
	st := newResumeStore(t)
	st.seed(3)
	v := st.open(0, snapping)
	greeted(t, v, true)
	v.send("s1 SELECT INBOX\r\n")
	_, _, snap := upTo(t, v, "s1")
	st.expunge(2)
	st.flag(3, `\Flagged`)
	// A FETCH by number may not carry an EXPUNGE (RFC 9051 §7.5.1): it tells
	// the flag change and holds the expunge.
	v.send("f1 FETCH 1:3 (FLAGS)\r\n")
	lines, _, later := upTo(t, v, "f1")
	if has(lines, "* 2 EXPUNGE") || !has(lines, `* 3 FETCH (FLAGS (\Flagged`) {
		t.Fatalf("FETCH with an expunge held read %q", lines)
	}
	if later != nil {
		snap = later
	}
	if snap == nil || snap.ViewCount != 3 {
		t.Fatalf("snapshot in force after the FETCH %+v, want the held message still counted", snap)
	}
	v.conn.Close() //nolint:errcheck

	r := st.open(0, resuming(snap.Encode(), nil))
	if g := greeted(t, r, true); !strings.HasPrefix(g, "* PREAUTH") {
		t.Fatalf("resume greeting %q, want PREAUTH", g)
	}
	r.send("n1 NOOP\r\n")
	lines, _, after := upTo(t, r, "n1")
	if !has(lines, "* 2 EXPUNGE") || !has(lines, "n1 OK") {
		t.Fatalf("after the resume NOOP read %q, want the held EXPUNGE", lines)
	}
	if after == nil || after.ViewCount != 2 {
		t.Fatalf("snapshot after the EXPUNGE %+v", after)
	}
}

// A snapshot naming a folder the user may not read is refused like a SELECT
// of it: BYE before any command. With read, the same snapshot resumes.
func TestASnapshotOfAFolderWithoutTheRightIsRefused(t *testing.T) {
	st := newResumeStore(t)
	st.acl = true
	maildirRoot := filepath.Join(st.home(), "Maildir")
	st.namespaces = []imapserver.NamespaceSpec{
		{Type: imapserver.NamespacePersonal, Prefix: "", Separator: '/', List: imapserver.ListYes},
		{Type: imapserver.NamespaceShared, Prefix: "Shared/", Separator: '/', Location: "maildir:" + maildirRoot, List: imapserver.ListYes},
	}
	st.seed(2)
	seedACL(t, maildirRoot, "INBOX", "user=user@test.com lr\n")
	v := st.open(0, snapping)
	greeted(t, v, true)
	v.send("s1 SELECT Shared/INBOX\r\n")
	lines, _, snap := upTo(t, v, "s1")
	if !has(lines, "s1 OK") || snap == nil || snap.Selected != "Shared/INBOX" {
		t.Fatalf("SELECT Shared/INBOX read %q, snapshot %+v", lines, snap)
	}
	v.conn.Close() //nolint:errcheck
	for _, tc := range []struct{ name, rights, want string }{
		{"with read", "lr", "* PREAUTH"},
		{"without read", "l", "* BYE [UNAVAILABLE]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedACL(t, maildirRoot, "INBOX", "user=user@test.com "+tc.rights+"\n")
			r := st.open(0, resuming(snap.Encode(), nil))
			if g := greeted(t, r, true); !strings.HasPrefix(g, tc.want) {
				t.Fatalf("greeting %q, want %s", g, tc.want)
			}
		})
	}
}

// A view older than the expunge history: the log was folded past the view's
// modseq, so the backend cannot say what the client missed and ends with BYE,
// though the count alone would rebuild.
func TestAViewOlderThanTheExpungeHistoryIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		fold bool
		want string
	}{
		{"history reaches the view", false, "* PREAUTH"},
		{"history folded past the view", true, "* BYE [UNAVAILABLE]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newResumeStore(t)
			st.seed(3)
			snap := selectSnapshot(t, st)
			if tc.fold {
				// Every write folds the log and keeps no .log.2.
				st.index = []file.Option{file.WithLogCompaction(1, 1, 0), file.WithLog2MaxAge(0)}
			}
			st.flag(1, `\Seen`)
			st.flag(2, `\Seen`)
			st.index = nil
			r := st.open(0, resuming(snap, nil))
			if g := greeted(t, r, true); !strings.HasPrefix(g, tc.want) {
				t.Fatalf("greeting %q, want %s", g, tc.want)
			}
		})
	}
}
