package imap_test

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/yarilomail/yarilo/v2/internal/auth/authtest"
	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/keyfile"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/storage/index/file"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailbox/maildir"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbuild"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks/lockstest"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// metadataServer serves opts on 127.0.0.1, the address every test client
// comes from, with the user's mail and the METADATA dict the caller made.
func metadataServer(t *testing.T, opts imapserver.Options) string {
	t.Helper()
	if opts.Mailbox == nil {
		opts.Mailbox = maildir.New()
	}
	opts.Index = file.New()
	opts.AuthRelay = authtest.RelayTo(t, &stubPassdb{user: "user@test.com", pass: "testpass"})
	srv := imapserver.New(opts)
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}

func memoryDict(t *testing.T) dict.Dict {
	t.Helper()
	md, err := dict.Open(dict.Config{Driver: "memory"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	return md
}

func capabilityLine(rc *rawConn) string {
	for _, l := range strings.Split(rc.cmd("CAPABILITY"), "\n") {
		if strings.HasPrefix(l, "* CAPABILITY ") {
			return l + " "
		}
	}
	rc.t.Fatal("no CAPABILITY line")
	return ""
}

// The three ways a client is told whether it has METADATA: every client
// (the default), a list that holds the client's address, and a list that
// does not or imap_metadata false.
func TestMetadataIsListedForTheClientsItIsOfferedTo(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts imapserver.Options
		want bool
	}{
		{"every client", imapserver.Options{}, true},
		{"client in the list", imapserver.Options{MetadataNetworks: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.1/32")}}, true},
		{"client outside the list", imapserver.Options{MetadataNetworks: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}, false},
		{"imap_metadata false", imapserver.Options{MetadataOffForClients: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Resolver = &mailbox.Resolver{Root: t.TempDir(), HomeTemplate: "%d/%n"}
			tc.opts.MetadataDict = memoryDict(t)
			rc := dialRaw(t, metadataServer(t, tc.opts))
			if caps := capabilityLine(rc); strings.Contains(caps, " METADATA ") {
				t.Fatalf("METADATA before login: %s", caps)
			}
			rc.login()
			if got := strings.Contains(capabilityLine(rc), " METADATA "); got != tc.want {
				t.Fatalf("METADATA listed %v after login, want %v", got, tc.want)
			}
			v := "a note"
			out := rc.cmd(`SETMETADATA INBOX (/private/comment "` + v + `")`)
			if got := strings.Contains(out, " OK"); got != tc.want {
				t.Fatalf("SETMETADATA /private/comment OK %v, want %v:\n%s", got, tc.want, out)
			}
		})
	}
}

// /private/specialuse is the folder's SPECIAL-USE, as LIST shows it: from
// the configuration or from CREATE (USE ...), nothing for a folder without
// one, and never written through METADATA, for a client in the networks or
// outside them (as the reference has it). A client without METADATA reaches
// that entry alone: another one is NO, and DEPTH over the scope answers with
// it only, though the dict holds more.
func TestSpecialUseIsTheFoldersAndAClientWithoutMetadataReachesItAlone(t *testing.T) {
	root, md := t.TempDir(), memoryDict(t)
	opts := func(nets ...string) imapserver.Options {
		o := imapserver.Options{Resolver: &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}, MetadataDict: md,
			SpecialUseDefaults: map[string]string{"Trash": `\Trash`}}
		for _, n := range nets {
			o.MetadataNetworks = append(o.MetadataNetworks, netip.MustParsePrefix(n))
		}
		return o
	}
	on := dialRaw(t, metadataServer(t, opts("127.0.0.0/8")))
	on.login()
	for _, cmd := range []string{`CREATE Trash`, `CREATE Projects (USE (\Archive))`, `CREATE Notes`, `SETMETADATA Trash (/private/comment "kept")`} {
		if out := on.cmd(cmd); !strings.Contains(out, " OK") {
			t.Fatalf("%s:\n%s", cmd, out)
		}
	}
	off := dialRaw(t, metadataServer(t, opts("192.0.2.0/24")))
	off.login()

	for name, rc := range map[string]*rawConn{"in the networks": on, "outside them": off} {
		for _, tc := range []struct{ folder, want string }{
			{"Trash", `"/private/specialuse" "\\Trash"`},
			{"Projects", `"/private/specialuse" "\\Archive"`},
			{"Notes", ""},
		} {
			out := rc.cmd(`GETMETADATA ` + tc.folder + ` /private/specialuse`)
			if !strings.Contains(out, " OK") || tc.want != "" && !strings.Contains(out, tc.want) || tc.want == "" && strings.Contains(out, "specialuse") {
				t.Errorf("%s: GETMETADATA %s /private/specialuse, want %q:\n%s", name, tc.folder, tc.want, out)
			}
		}
		if out := rc.cmd(`SETMETADATA Notes (/private/specialuse "\\Junk")`); !strings.Contains(out, " NO ") || !strings.Contains(out, "cannot be changed") {
			t.Errorf("%s: SETMETADATA /private/specialuse:\n%s", name, out)
		}
		if out := rc.cmd(`GETMETADATA Notes /private/specialuse`); strings.Contains(out, "Junk") {
			t.Errorf("%s: the refused SET reached the folder:\n%s", name, out)
		}
	}

	for _, cmd := range []string{
		`GETMETADATA Trash /private/comment`,
		`GETMETADATA Trash (/private/specialuse /private/comment)`,
		`GETMETADATA "" /private/specialuse`,
		`SETMETADATA Trash (/private/comment "changed")`,
		`SETMETADATA Trash (/shared/imapsieve/script "act")`,
	} {
		if out := off.cmd(cmd); !strings.Contains(out, " NO ") {
			t.Errorf("outside the networks, %s answered without NO:\n%s", cmd, out)
		}
	}
	out := off.cmd(`GETMETADATA (DEPTH infinity) Trash /private`)
	if !strings.Contains(out, `"/private/specialuse" "\\Trash"`) || strings.Contains(out, "/private/comment") || !strings.Contains(out, " OK") {
		t.Fatalf("outside the networks, DEPTH over /private:\n%s", out)
	}
	out = on.cmd(`GETMETADATA (DEPTH infinity) Trash /private`)
	if !strings.Contains(out, `"/private/specialuse" "\\Trash"`) || !strings.Contains(out, `"kept"`) {
		t.Fatalf("in the networks, DEPTH over /private:\n%s", out)
	}
}

// imapsieve reads its binding from the METADATA dict, not through the
// client's commands: a script bound by a client that has METADATA runs for a
// client that has not.
func TestImapSieveRunsForAClientWithoutMetadata(t *testing.T) {
	scriptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(scriptDir, "act.sieve"), []byte(imapSieveScript), 0o600); err != nil {
		t.Fatal(err)
	}
	eng := sieve.New(config.SieveConfig{
		Enabled: true, MaxRedirects: 32, MaxActions: 32, MaxScriptSize: 65536,
		DefaultName: "yarilo", ImapSieveEnabled: true, ImapSieveScriptDir: scriptDir,
	}, nil, nil, nil)
	root, md := t.TempDir(), memoryDict(t)
	opts := func(off bool) imapserver.Options {
		return imapserver.Options{Resolver: &mailbox.Resolver{Root: root, HomeTemplate: "%d/%n"}, MetadataDict: md,
			SieveEngine: eng, MetadataOffForClients: off}
	}
	on := dialRaw(t, metadataServer(t, opts(false)))
	on.login()
	if out := on.cmd(`SETMETADATA INBOX (/shared/imapsieve/script "act")`); !strings.Contains(out, " OK") {
		t.Fatalf("bind:\n%s", out)
	}
	off := dialRaw(t, metadataServer(t, opts(true)))
	off.login()
	off.appendMsg("INBOX")
	if out := off.cmd(`STATUS INBOX (MESSAGES)`); !strings.Contains(out, "MESSAGES 0") {
		t.Fatalf("INBOX kept the message:\n%s", out)
	}
	if out := off.cmd(`STATUS Archive (MESSAGES)`); !strings.Contains(out, "MESSAGES 1") {
		t.Fatalf("Archive did not get it:\n%s", out)
	}
}

// Under user_key: none the user key lives in the METADATA dict: a client
// without METADATA writes and reads its mail under folder keys, and the key
// is in the dict.
func TestFolderKeysInTheDictServeAClientWithoutMetadata(t *testing.T) {
	dir := t.TempDir()
	server, _ := age.GenerateX25519Identity()
	write := func(name, data string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := config.Defaults()
	sc := cfg.Storage
	sc.MailCrypt.Write, sc.MailCrypt.PublicKey, sc.MailCrypt.PrivateKeys = "age", "", ""
	sc.MailCrypt.Keys, sc.MailCrypt.KeyType, sc.MailCrypt.UserKey = "folder", keyfile.X25519, "none"
	sc.MailCrypt.ServerPublicKey = write("spub", server.Recipient().String())
	sc.MailCrypt.ServerPrivateKeys = write("spriv", server.String())
	sc.MailTempDir = filepath.Join(dir, "tmp")
	sc.MaildirRoot = filepath.Join(dir, "mail")
	cfg.Storage = sc
	dictPath := filepath.Join(dir, "metadata.dict")
	cfg.Dicts = map[string]config.DictConfig{"metadata": {Driver: "file", Settings: map[string]any{"path": dictPath}}}
	md, err := dict.Open(dict.Config{Driver: "file", Settings: map[string]any{"path": dictPath}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = md.Close() })
	mailboxbuild.SetMetadataDict(cfg, md)
	t.Cleanup(func() { mailboxbuild.SetMetadataDict(&config.Config{}, nil) })

	off := dialRaw(t, metadataServer(t, imapserver.Options{
		Mailbox:  mailboxbuild.ByDriver("maildir", sc, lockstest.Server(t)()),
		Resolver: &mailbox.Resolver{Root: sc.MaildirRoot, HomeTemplate: "%d/%n"}, MetadataDict: md,
		MetadataOffForClients: true,
	}))
	off.login()
	off.appendMsg("INBOX")
	if out := off.cmd(`SELECT INBOX`); !strings.Contains(out, "1 EXISTS") {
		t.Fatalf("SELECT:\n%s", out)
	}
	if out := off.cmd(`FETCH 1 (BODY.PEEK[TEXT])`); !strings.Contains(out, "hi") || strings.Contains(out, " NO ") {
		t.Fatalf("FETCH under folder keys:\n%s", out)
	}
	if b, err := os.ReadFile(dictPath); err != nil || !strings.Contains(string(b), "crypt") {
		t.Fatalf("the dict holds no key (%v): %s", err, b)
	}
}
