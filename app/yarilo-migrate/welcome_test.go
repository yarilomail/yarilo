package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/config"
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

// beginFails refuses every write.
type beginFails struct{ dict.Dict }

func (beginFails) Begin(context.Context, *dict.OpSettings) (dict.Tx, error) {
	return nil, errors.New("dict down")
}

// A user whose entry cannot be written is a failed migration, named so: its
// first login would otherwise send a welcome to a mailbox from elsewhere. A
// dry run writes no entry.
func TestTheWelcomeEntryFailureAndTheDryRun(t *testing.T) {
	md, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": "%h/yarilo-metadata.json"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	run := func(d dict.Dict) (*mailbox.Resolver, error) {
		box, err := pickBackend("sdbox", nil)
		if err != nil {
			t.Fatal(err)
		}
		src, dst := t.TempDir(), t.TempDir()
		os.MkdirAll(filepath.Join(src, "example.com", "alice"), 0o700) //nolint:errcheck
		resolver := &mailbox.Resolver{Root: dst, HomeTemplate: "%d/%n"}
		_, _, err = migrateUser(stubWalker{}, src, box, file.New(), resolver, importOpts{Driver: "sdbox", Metadata: d}, importUser)
		return resolver, err
	}
	if _, err := run(beginFails{md}); err == nil || !strings.Contains(err.Error(), "welcome entry "+importUser) {
		t.Fatalf("a refused entry: %v, want the migration to fail naming it", err)
	}
	*flagDry = true
	t.Cleanup(func() { *flagDry = false })
	resolver, err := run(md)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := resolver.UserInfo(importUser, "")
	if _, found, _ := md.Lookup(context.Background(), &dict.OpSettings{Username: importUser, HomeDir: info.Home}, welcome.Entry); found {
		t.Error("a dry run wrote the entry")
	}
}

// A dict the tool cannot open itself goes through yarilo-dict, which needs an
// address; with one the tool gets a client and fails nothing at open; with
// internal TLS and no files the TLS setup is the error.
func TestTheMetadataDictOutsideTheHome(t *testing.T) {
	cfg := &config.Config{}
	dc := config.DictConfig{Driver: "redis"}
	if _, err := openMetadataDict(cfg, dc); err == nil || !strings.Contains(err.Error(), "dict_service.dict_addr is required") {
		t.Fatalf("no address: %v", err)
	}
	cfg.DictService.DictAddr = "127.0.0.1:1"
	d, err := openMetadataDict(cfg, dc)
	if err != nil || d == nil {
		t.Fatalf("with an address: %v", err)
	}
	_ = d.Close()
	cfg.InternalTLS.Enabled = true
	cfg.InternalTLS.Cert = filepath.Join(t.TempDir(), "missing.pem")
	if _, err := openMetadataDict(cfg, dc); err == nil {
		t.Fatal("internal TLS without its files opened a client")
	}
}
