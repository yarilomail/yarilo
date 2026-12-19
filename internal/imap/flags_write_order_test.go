package imap_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
)

// maildirNameSet is the flags and keywords the one message's name under dir
// carries, decoded with its folder's keyword file.
func maildirNameSet(t *testing.T, dir string) []string {
	t.Helper()
	var name string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Base(filepath.Dir(p)) == "cur" && strings.Contains(d.Name(), ":2,") {
			name = p
		}
		return nil
	})
	if name == "" {
		t.Fatal("no message under cur/")
	}
	letters := map[byte]string{}
	if raw, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(name)), "dovecot-keywords")); err == nil {
		for _, l := range strings.Split(string(raw), "\n") {
			n, kw, ok := strings.Cut(strings.TrimSpace(l), " ")
			if i, err := strconv.Atoi(n); ok && err == nil {
				letters[byte('a'+i)] = kw
			}
		}
	}
	system := map[byte]string{'D': `\Draft`, 'F': `\Flagged`, 'R': `\Answered`, 'S': `\Seen`, 'T': `\Deleted`}
	_, info, _ := strings.Cut(filepath.Base(name), ":2,")
	var out []string
	for i := 0; i < len(info); i++ {
		if s, ok := system[info[i]]; ok {
			out = append(out, s)
		} else if kw, ok := letters[info[i]]; ok {
			out = append(out, kw)
		}
	}
	slices.Sort(out)
	return out
}

// Two sessions, each its own process over one maildir, STORE one message;
// the second session's write reaches storage before the first's. The name
// and what a new session reads both end with the later STORE's set.
func TestTwoSessionsStoringOneMessageEndWithTheLaterSet(t *testing.T) {
	add := func(kw string) *imaplib.StoreFlags {
		return &imaplib.StoreFlags{Op: imaplib.StoreFlagsAdd, Silent: true, Flags: []imaplib.Flag{imaplib.Flag(kw)}}
	}
	for _, tc := range []struct {
		name          string
		first, second *imaplib.StoreFlags
		want          []string
	}{
		{"add and add", add("$First"), add("$Second"), []string{"$First", "$Second"}},
		{"add and remove", add("$First"), &imaplib.StoreFlags{Op: imaplib.StoreFlagsDel, Silent: true, Flags: []imaplib.Flag{"$First"}}, nil},
		{"add against replace", add("$First"), &imaplib.StoreFlags{Op: imaplib.StoreFlagsSet, Silent: true, Flags: []imaplib.Flag{"$Second"}}, []string{"$Second"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a := startTestServerIn(t, dir)
			b := startTestServerIn(t, dir)
			for _, c := range []*imapclient.Client{a, b} {
				if err := c.Login("user@test.com", "testpass").Wait(); err != nil {
					t.Fatal(err)
				}
			}
			appendMsg(t, a, "INBOX")
			for _, c := range []*imapclient.Client{a, b} {
				if _, err := c.Select("INBOX", nil).Wait(); err != nil {
					t.Fatal(err)
				}
			}
			atWrite, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			defer mailboxbase.SetTestBeforeFlagStoreWrite(func(string) {
				first := false
				once.Do(func() { first = true })
				if first {
					close(atWrite)
					select {
					case <-release:
					case <-time.After(10 * time.Second):
					}
				}
			})()
			stored := make(chan error, 1)
			go func() { stored <- a.Store(imaplib.SeqSetNum(1), tc.first, nil).Close() }()
			select {
			case <-atWrite:
			case <-time.After(10 * time.Second):
				t.Fatal("the first STORE never reached its storage write")
			}
			if err := b.Store(imaplib.SeqSetNum(1), tc.second, nil).Close(); err != nil {
				t.Fatal(err)
			}
			close(release)
			if err := <-stored; err != nil {
				t.Fatal(err)
			}
			if got := maildirNameSet(t, dir); !slices.Equal(got, tc.want) {
				t.Errorf("the name carries %v, want %v", got, tc.want)
			}
			c := startTestServerIn(t, dir)
			if err := c.Login("user@test.com", "testpass").Wait(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Select("INBOX", nil).Wait(); err != nil {
				t.Fatal(err)
			}
			msgs, err := c.Fetch(imaplib.SeqSetNum(1), &imaplib.FetchOptions{Flags: true}).Collect()
			if err != nil || len(msgs) != 1 {
				t.Fatalf("fetch: %v %d", err, len(msgs))
			}
			var got []string
			for _, f := range msgs[0].Flags {
				if f != `\Recent` {
					got = append(got, string(f))
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("a new session reads %v, want %v", got, tc.want)
			}
		})
	}
}
