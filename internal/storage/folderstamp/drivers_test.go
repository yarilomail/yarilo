package folderstamp_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/internal/storage/folderstamp"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type driver struct {
	name  string
	open  func(home string) mailbox.UserMailbox
	store func(home string) string // where the stamp lives
	dir   func(store, folder string) string
}

var drivers = []driver{
	{"sdbox",
		func(h string) mailbox.UserMailbox {
			return dboxv2.New().OpenUser(&mailbox.UserInfo{Username: "u@x", Home: h})
		},
		func(h string) string { return filepath.Join(h, "sdbox") },
		func(s, f string) string { return filepath.Join(s, "mailboxes", f, "dbox-Mails") }},
	{"mdbox",
		func(h string) mailbox.UserMailbox {
			return mdbox.New().OpenUser(&mailbox.UserInfo{Username: "u@x", Home: h})
		},
		func(h string) string { return filepath.Join(h, "mdbox") },
		func(s, f string) string { return filepath.Join(s, "mailboxes", f, "dbox-Mails") }},
	{"maildir",
		func(h string) mailbox.UserMailbox {
			return maildir.New().OpenUser(&mailbox.UserInfo{Username: "u@x", Home: h, MailPath: filepath.Join(h, "Maildir")})
		},
		func(h string) string { return filepath.Join(h, "Maildir") },
		func(s, f string) string { return filepath.Join(s, "."+f, "cur") }},
}

type kept interface {
	KeptFolders() ([]mailbox.FolderEntry, error)
}

func token(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, folderstamp.FileName))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func names(t *testing.T, list func() ([]mailbox.FolderEntry, error)) []string {
	t.Helper()
	es, err := list()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name)
	}
	slices.Sort(out)
	return out
}

// stampWrites is how many stamps changes have written so far.
func stampWrites(t *testing.T) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var n float64
	for _, mf := range mfs {
		if mf.GetName() != "mailbox_folder_stamp_writes_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "by" && l.GetValue() == "change" {
					n += m.GetCounter().GetValue()
				}
			}
		}
	}
	return n
}

func keepOn(t *testing.T) {
	t.Helper()
	folderstamp.SetKeep(folderstamp.Keep{Age: time.Minute, Users: 8})
	t.Cleanup(func() { folderstamp.SetKeep(folderstamp.Keep{}) })
}

// Every change to the folder list made through a driver changes the stamp, a
// message save does not, and a list kept by one opening of the account sees a
// folder made, renamed or removed through another, as a migration's direct
// driver calls are (#2773).
func TestDriversStampTheirFolderListChanges(t *testing.T) {
	keepOn(t)
	for _, d := range drivers {
		t.Run(d.name, func(t *testing.T) {
			home := t.TempDir()
			a, b := d.open(home), d.open(home)
			if err := a.Init(); err != nil {
				t.Fatal(err)
			}
			ka := a.(kept)
			dir := d.store(home)
			names(t, ka.KeptFolders) // makes the stamp
			last := token(t, dir)
			changed := func(what string, want bool) {
				t.Helper()
				now := token(t, dir)
				if (now != last) != want {
					t.Fatalf("%s: stamp changed=%v, want %v", what, now != last, want)
				}
				last = now
			}
			if err := b.Create("Work"); err != nil {
				t.Fatal(err)
			}
			changed("create", true)
			if got := names(t, ka.KeptFolders); !slices.Contains(got, "Work") {
				t.Fatalf("after create through another opening: %v", got)
			}
			body := "Subject: s\r\n\r\nbody\r\n"
			if _, _, _, err := b.Save("Work", strings.NewReader(body), 1, int64(len(body)), nil, nil, [16]byte{1}); err != nil {
				t.Fatal(err)
			}
			changed("save", false)
			if err := b.Rename("Work", "Done"); err != nil {
				t.Fatal(err)
			}
			changed("rename", true)
			if got := names(t, ka.KeptFolders); !slices.Contains(got, "Done") || slices.Contains(got, "Work") {
				t.Fatalf("after rename through another opening: %v", got)
			}
			if err := b.Delete("Done"); err != nil {
				t.Fatal(err)
			}
			changed("delete", true)
			if got := names(t, ka.KeptFolders); slices.Contains(got, "Done") {
				t.Fatalf("after delete through another opening: %v", got)
			}
		})
	}
}

// Only the delivery's quota check answers from the kept list: ListFolders, as
// LIST and every other caller use it, walks every time and sees a folder made
// outside yarilo at once, while the kept list waits for a stamp or its age.
func TestListFoldersStillWalks(t *testing.T) {
	keepOn(t)
	for _, d := range drivers {
		t.Run(d.name, func(t *testing.T) {
			home := t.TempDir()
			u := d.open(home)
			if err := u.Init(); err != nil {
				t.Fatal(err)
			}
			names(t, u.(kept).KeptFolders)
			if err := os.MkdirAll(d.dir(d.store(home), "Outside"), 0o700); err != nil {
				t.Fatal(err)
			}
			if got := names(t, u.ListFolders); !slices.Contains(got, "Outside") {
				t.Fatalf("ListFolders %v misses a folder made outside yarilo", got)
			}
			if got := names(t, u.(kept).KeptFolders); slices.Contains(got, "Outside") {
				t.Fatalf("the kept list %v saw an unstamped change within its age", got)
			}
		})
	}
}

// Renaming a folder that holds a child is one change to the list: one stamp.
func TestRenamingAParentIsOneStamp(t *testing.T) {
	for _, d := range drivers[:2] { // dbox folders nest; maildir++ is flat
		t.Run(d.name, func(t *testing.T) {
			u := d.open(t.TempDir())
			if err := u.Init(); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"A", "A/B"} {
				if err := u.Create(f); err != nil {
					t.Fatal(err)
				}
			}
			before := stampWrites(t)
			if err := u.Rename("A", "C"); err != nil {
				t.Fatal(err)
			}
			if got := stampWrites(t) - before; got != 1 {
				t.Fatalf("renaming a parent wrote %v stamps, want 1", got)
			}
		})
	}
}
