package folderstamp_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/folderstamp"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/dboxv2"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/mdbox"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

type driver struct {
	name  string
	open  func(home string) mailbox.UserMailbox
	stamp func(home string) string
}

var drivers = []driver{
	{"sdbox", func(h string) mailbox.UserMailbox {
		return dboxv2.New().OpenUser(&mailbox.UserInfo{Username: "u@x", Home: h})
	}, func(h string) string { return filepath.Join(h, "sdbox") }},
	{"mdbox", func(h string) mailbox.UserMailbox {
		return mdbox.New().OpenUser(&mailbox.UserInfo{Username: "u@x", Home: h})
	}, func(h string) string { return filepath.Join(h, "mdbox") }},
	{"maildir", func(h string) mailbox.UserMailbox {
		return maildir.New().OpenUser(&mailbox.UserInfo{Username: "u@x", Home: h, MailPath: filepath.Join(h, "Maildir")})
	}, func(h string) string { return filepath.Join(h, "Maildir") }},
}

func token(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, folderstamp.FileName))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func names(t *testing.T, u mailbox.UserMailbox) []string {
	t.Helper()
	es, err := u.ListFolders()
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

// Every change to the folder list made through a driver changes the stamp, a
// message save does not, and a list kept by one opening of the account sees a
// folder made, renamed or removed through another, as a migration's direct
// driver calls are (#2773).
func TestDriversStampTheirFolderListChanges(t *testing.T) {
	folderstamp.SetKeep(folderstamp.Keep{Timeout: time.Minute, Users: 8})
	t.Cleanup(func() { folderstamp.SetKeep(folderstamp.Keep{}) })
	for _, d := range drivers {
		t.Run(d.name, func(t *testing.T) {
			home := t.TempDir()
			a, b := d.open(home), d.open(home)
			if err := a.Init(); err != nil {
				t.Fatal(err)
			}
			dir := d.stamp(home)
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
			if got := names(t, a); !slices.Contains(got, "Work") {
				t.Fatalf("after create through another opening: %v", got)
			}
			body := "Subject: s\r\n\r\nbody\r\n"
			if _, _, _, err := b.Save("Work", strings.NewReader(body), 1, int64(len(body)), nil, nil, [16]byte{1}); err != nil {
				t.Fatal(err)
			}
			changed("save", false)
			names(t, a) // kept: the list did not change
			if err := b.Rename("Work", "Done"); err != nil {
				t.Fatal(err)
			}
			changed("rename", true)
			if got := names(t, a); !slices.Contains(got, "Done") || slices.Contains(got, "Work") {
				t.Fatalf("after rename through another opening: %v", got)
			}
			if err := b.Delete("Done"); err != nil {
				t.Fatal(err)
			}
			changed("delete", true)
			if got := names(t, a); slices.Contains(got, "Done") {
				t.Fatalf("after delete through another opening: %v", got)
			}
		})
	}
}
