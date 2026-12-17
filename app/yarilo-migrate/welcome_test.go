package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	_ "github.com/yarilomail/yarilo/v2/pkg/dict/file" // the file driver
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// A user brought in is marked skipped, with mail or without: a mailbox from
// elsewhere is not new, and its first login sends no welcome.
func TestAMigratedUserIsMarkedSkipped(t *testing.T) {
	for _, tc := range []struct {
		name string
		msgs []sourceMessage
	}{
		{"with mail", []sourceMessage{{Folder: "INBOX", Body: []byte("From: a@b\r\n\r\n1\r\n")}}},
		{"empty", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			md, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = md.Close() })
			box, err := pickBackend("sdbox", nil)
			if err != nil {
				t.Fatal(err)
			}
			src, dst := t.TempDir(), t.TempDir()
			os.MkdirAll(filepath.Join(src, "example.com", "alice"), 0o700) //nolint:errcheck
			resolver := &mailbox.Resolver{Root: dst, HomeTemplate: "%d/%n"}
			if _, _, err := migrateUser(stubWalker{msgs: tc.msgs}, src, box, file.New(), resolver, importOpts{Driver: "sdbox", Metadata: md}, importUser); err != nil {
				t.Fatal(err)
			}
			info, err := resolver.UserInfo(importUser, "")
			if err != nil {
				t.Fatal(err)
			}
			v, found, err := md.Lookup(context.Background(), &dict.OpSettings{Username: importUser, HomeDir: info.Home}, welcome.Entry)
			if err != nil || !found || !strings.HasPrefix(string(v[0]), "skipped ") {
				t.Fatalf("entry %q found=%v err=%v, want skipped", v, found, err)
			}
		})
	}
}
