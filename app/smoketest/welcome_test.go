package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	imapserver "github.com/yarilomail/yarilo/v2/internal/imap"
	"github.com/yarilomail/yarilo/v2/internal/welcome"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

func TestWelcomeSeen(t *testing.T) {
	sel := func(n string) []string {
		return []string{"* FLAGS (\\Seen)", "* " + n + " EXISTS", "* OK [UIDVALIDITY 7] ok"}
	}
	fetch := func(uid, id string) []string {
		return []string{"* 1 FETCH (UID " + uid + " BODY[HEADER.FIELDS (MESSAGE-ID)] {40}Message-ID: " + id + "\r\n\r\n)"}
	}
	for _, tc := range []struct {
		name       string
		sel, fetch []string
		want       string
	}{
		{"the welcome", sel("1"), fetch("1", "<welcome.0a1b@d00001.test>"), ""},
		{"no message", sel("0"), nil, `"0" messages`},
		{"a second one", sel("2"), fetch("1", "<welcome.0a1b@d00001.test>"), `"2" messages`},
		{"another message", sel("1"), fetch("1", "<abc@x>"), "<abc@x>"},
		{"not UID 1", sel("1"), fetch("2", "<welcome.0a1b@d00001.test>"), `UID "2"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := welcomeSeen(tc.sel, tc.fetch)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
}

// The row against yarilo's own IMAP server: with the welcome on, a new user
// passes it; with it off, the row fails on the empty INBOX.
func TestWelcomeRowAgainstTheServer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "default.eml"), []byte("Subject: Welcome %u\n\nHello.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := startStand(t)
	s.metadata = mustMemoryDict(t)
	w, err := welcome.New(config.WelcomeConfig{MessageFile: filepath.Join(dir, "%d.eml"), LockTTL: 30, LockWait: 35}, s.metadata, s.locker)
	if err != nil {
		t.Fatal(err)
	}
	s.withIMAP(t, func(o *imapserver.Options) { o.Welcome = w })
	if err := checkWelcome(standUser, standPass); err != nil {
		t.Fatalf("welcome on: %v", err)
	}

	off := startStand(t)
	off.withIMAP(t)
	if err := checkWelcome(standUser, standPass); err == nil || !strings.Contains(err.Error(), `"0" messages`) {
		t.Fatalf("welcome off: %v, want the empty INBOX named", err)
	}
}
