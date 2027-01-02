package dboxv2

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

func newTestUser(t *testing.T) (*Backend, mailbox.UserMailbox, string) {
	t.Helper()
	home := t.TempDir()
	be := New()
	mb := be.OpenUser(&mailbox.UserInfo{Username: "alice@example.com", Home: home})
	if err := mb.Init(); err != nil {
		t.Fatalf("init: %v", err)
	}
	return be, mb, home
}

// The account's UIDVALIDITY counter is the allocator's: Init writes none of its
// own, and a store that has one from before keeps working with it (#3149).
func TestInitWritesNoCounter(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  map[string]string // files of control/, by name
	}{
		{"a new account", nil},
		{"a counter from before", map[string]string{"yarilo-uidvalidity": "5f00aa11"}},
		{"a counter under the other name", map[string]string{"dovecot-uidvalidity": "5f00aa11\n"}},
		{"a counter that does not parse", map[string]string{"yarilo-uidvalidity": "not hex\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			control := filepath.Join(home, "sdbox", "control")
			for name, body := range tc.old {
				if err := os.MkdirAll(control, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(control, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			mb := New().OpenUser(&mailbox.UserInfo{Username: "alice@example.com", Home: home})
			if err := mb.Init(); err != nil {
				t.Fatalf("init: %v", err)
			}
			if _, err := os.Stat(filepath.Join(home, "sdbox", "mailboxes", "INBOX", "dbox-Mails")); err != nil {
				t.Errorf("INBOX: %v", err)
			}
			name, _ := saveNamed(t, mb, "INBOX", "Subject: c\r\n\r\nc\r\n", 1, [16]byte{})
			rc, err := mb.Fetch("INBOX", name, false)
			if err != nil {
				t.Fatalf("fetch: %v", err)
			}
			rc.Close() //nolint:errcheck

			got := map[string]string{}
			entries, err := os.ReadDir(control)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			for _, e := range entries {
				b, err := os.ReadFile(filepath.Join(control, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				got[e.Name()] = string(b)
			}
			if !maps.Equal(got, tc.old) {
				t.Errorf("control/ holds %q, want %q", got, tc.old)
			}
			if _, err := os.Stat(control); len(tc.old) == 0 && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("control/ of a new account: %v, want none", err)
			}
		})
	}
}

func TestSaveFetchRoundTrip(t *testing.T) {
	_, mb, home := newTestUser(t)
	body := "From: a@x\r\nTo: b@y\r\nSubject: hi\r\n\r\nbody bytes\r\n"

	name, _ := saveNamed(t, mb, "INBOX", body, 7, [16]byte{})
	if name != "u.7" {
		t.Errorf("final name = %q, want u.7", name)
	}
	finalPath := filepath.Join(home, "sdbox", "mailboxes", "INBOX", "dbox-Mails", name)
	if _, err := os.Stat(finalPath); err != nil {
		t.Fatalf("final file not on disk: %v", err)
	}
	// No stray .temp.* must remain after Save returns.
	entries, _ := os.ReadDir(filepath.Dir(finalPath))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".temp.") {
			t.Errorf("orphan temp file after Save: %s", e.Name())
		}
	}

	rc, err := mb.Fetch("INBOX", name, false)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	defer rc.Close()
	gotBytes, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(gotBytes) != body {
		t.Errorf("fetch body drift:\n got %q\nwant %q", gotBytes, body)
	}
}

func TestSaveCRLFNormalisation(t *testing.T) {
	_, mb, _ := newTestUser(t)
	lf := "line one\nline two\n"
	name, vsize := saveNamed(t, mb, "INBOX", lf, 1, [16]byte{})
	// Save must return the virtual (CRLF) size so the index records it and
	// RFC822.SIZE stays stable: 18 physical bytes + 2 bare LFs = 20 (#892).
	if wantV := uint32(len(lf) + 2); vsize != wantV {
		t.Errorf("Save vsize = %d, want %d", vsize, wantV)
	}
	rc, err := mb.Fetch("INBOX", name, false)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := "line one\r\nline two\r\n"
	if string(got) != want {
		t.Errorf("CRLF body drift:\n got %q\nwant %q", got, want)
	}
}

func TestCopyHardlinks(t *testing.T) {
	_, mb, home := newTestUser(t)
	src, _ := saveNamed(t, mb, "INBOX", "payload", 3, [16]byte{})
	if err := mb.Create("Sent"); err != nil {
		t.Fatalf("create dest folder: %v", err)
	}
	u := mb.(*userMailbox)
	dst, err := u.Copy("INBOX", src, "Sent", 1)
	if err != nil {
		t.Fatalf("copy: %v", err)
	}
	if dst != "u.1" {
		t.Errorf("copy dst name = %q, want u.1", dst)
	}
	srcInfo, err := os.Stat(filepath.Join(home, "sdbox", "mailboxes", "INBOX", "dbox-Mails", src))
	if err != nil {
		t.Fatalf("stat src: %v", err)
	}
	dstInfo, err := os.Stat(filepath.Join(home, "sdbox", "mailboxes", "Sent", "dbox-Mails", dst))
	if err != nil {
		t.Fatalf("stat dst: %v", err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Error("Copy did not hardlink - IMAP COPY would not be O(1)")
	}
}

func TestRemoveIdempotent(t *testing.T) {
	_, mb, _ := newTestUser(t)
	if err := mb.Remove("INBOX", "u.9999"); err != nil {
		t.Errorf("Remove of missing file should be no-op, got: %v", err)
	}
}

func TestListAndFolderOps(t *testing.T) {
	_, mb, _ := newTestUser(t)
	for _, uid := range []uint32{1, 2, 3} {
		saveNamed(t, mb, "INBOX", "msg", uid, [16]byte{})
	}
	msgs, err := mb.List("INBOX")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3", len(msgs))
	}
	for _, m := range msgs {
		if _, perr := mailboxbase.MessagePath(mb, "INBOX", m); perr != nil {
			t.Errorf("uid %d cannot be named: %v", m.UID, perr)
		}
	}

	if err := mb.Create("Sent"); err != nil {
		t.Fatalf("create: %v", err)
	}
	ok, err := mb.FolderExists("Sent")
	if err != nil || !ok {
		t.Errorf("Sent should exist: ok=%v err=%v", ok, err)
	}

	folders, err := mb.ListFolders()
	if err != nil {
		t.Fatalf("listfolders: %v", err)
	}
	got := map[string]bool{}
	for _, f := range folders {
		got[f.Name] = true
	}
	if !got["INBOX"] || !got["Sent"] {
		t.Errorf("ListFolders = %v, want INBOX+Sent", folders)
	}

	if err := mb.Rename("Sent", "Archive"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if ok, _ := mb.FolderExists("Archive"); !ok {
		t.Error("Archive should exist after rename")
	}
	if ok, _ := mb.FolderExists("Sent"); ok {
		t.Error("Sent should not exist after rename")
	}

	if err := mb.Delete("Archive"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if ok, _ := mb.FolderExists("Archive"); ok {
		t.Error("Archive should not exist after delete")
	}
}

// TestDeleteRemovesFolderDir locks that Delete removes the whole folder
// directory (mailboxes/<name>), not just its dbox-Mails leaf - otherwise
// an empty mailbox shell is left behind on shared storage.
func TestDeleteRemovesFolderDir(t *testing.T) {
	_, mb, home := newTestUser(t)
	if err := mb.Create("Sent"); err != nil {
		t.Fatalf("create: %v", err)
	}
	folderDir := filepath.Join(home, "sdbox", "mailboxes", "Sent")
	if _, err := os.Stat(folderDir); err != nil {
		t.Fatalf("folder dir not created: %v", err)
	}
	if err := mb.Delete("Sent"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(folderDir); !os.IsNotExist(err) {
		t.Errorf("folder dir shell survived Delete: stat err=%v", err)
	}
}

func TestScanRecoversGUIDAndSize(t *testing.T) {
	_, mb, _ := newTestUser(t)
	body := "hello world"
	saveNamed(t, mb, "INBOX", body, 42, [16]byte{})

	recs, err := mb.Scan("INBOX")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	r := recs[0]
	if r.Filename != "u.42" {
		t.Errorf("filename = %q, want u.42", r.Filename)
	}
	var zero [16]byte
	if r.GUID == zero {
		t.Error("scan did not recover GUID from metadata block")
	}
	if r.VSize == 0 {
		t.Error("scan did not recover virtual size")
	}
	if r.InternalDate.IsZero() {
		t.Error("scan did not recover internal date")
	}
}

func TestListFoldersIgnoresLooseDirs(t *testing.T) {
	_, mb, home := newTestUser(t)
	stray := filepath.Join(home, "sdbox", "mailboxes", "stray")
	if err := os.MkdirAll(stray, 0o700); err != nil {
		t.Fatal(err)
	}
	folders, err := mb.ListFolders()
	if err != nil {
		t.Fatalf("listfolders: %v", err)
	}
	for _, f := range folders {
		if f.Name == "stray" {
			t.Errorf("stray dir without dbox-Mails should not appear in folders: %v", folders)
		}
	}
}

func TestNeedsCRLFNormalisation(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"already\r\nwrapped\r\n", false},
		{"unix\nstyle\n", true},
		{"mixed\r\nand\nback\r\n", true},
		{"no newlines", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := needsCRLFNormalisation([]byte(tc.in)); got != tc.want {
			t.Errorf("needsCRLFNormalisation(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// Save must store a caller-supplied GUID verbatim, and Move must keep it.
func TestSaveGUIDAndMovePreservesIt(t *testing.T) {
	_, mb, _ := newTestUser(t)
	var want [16]byte
	for i := range want {
		want[i] = byte(i + 1)
	}
	temp, _, got, err := mb.Save("INBOX", strings.NewReader("body\r\n"), 0, 6, nil, nil, want)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	name, err := mb.(mailbox.UIDNamer).AssignUID("INBOX", temp, 1)
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	if got != want {
		t.Fatalf("Save guid = %x, want %x", got, want)
	}
	metas, err := mb.List("INBOX")
	if err != nil || len(metas) != 1 {
		t.Fatalf("list: %v (%d entries)", err, len(metas))
	}
	if metas[0].GUID != want {
		t.Errorf("List guid = %x, want %x", metas[0].GUID, want)
	}
	if err := mb.Create("Archive"); err != nil {
		t.Fatalf("create: %v", err)
	}
	newName, moved, err := mb.Move("INBOX", "Archive", name, [16]byte{})
	if err != nil {
		t.Fatalf("move: %v", err)
	}
	if moved != want {
		t.Errorf("Move guid = %x, want %x", moved, want)
	}
	recs, err := mb.Scan("Archive")
	if err != nil || len(recs) != 1 {
		t.Fatalf("scan: %v (%d records)", err, len(recs))
	}
	if recs[0].Filename != newName || recs[0].GUID != want {
		t.Errorf("scan rec = %q/%x, want %q/%x", recs[0].Filename, recs[0].GUID, newName, want)
	}
	if left, _ := mb.List("INBOX"); len(left) != 0 {
		t.Errorf("source folder still holds %d messages", len(left))
	}
}

// dbox keeps flags and keywords in the index, not in storage, so a scan reports
// neither -- and a rebuild reads that emptiness as "keep what the index has".
// A driver that started putting keywords in ScanRecord.Flags instead would make
// the rebuild replace the index's set with a flags-only one (#1605).
func TestScanReportsNoFlagsOrKeywords(t *testing.T) {
	_, mb, _ := newTestUser(t)
	body := "hello world"
	saveNamed(t, mb, "INBOX", body, 1, [16]byte{})
	recs, err := mb.Scan("INBOX")
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	if len(recs[0].Flags) != 0 || len(recs[0].Keywords) != 0 {
		t.Errorf("Flags = %v, Keywords = %v; storage holds neither", recs[0].Flags, recs[0].Keywords)
	}
}
