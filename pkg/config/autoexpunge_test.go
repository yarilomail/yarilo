package config

import (
	"strings"
	"testing"
	"time"
)

// The reference's units and their words, a bare number as seconds; no month,
// no year, and nothing past what 32 bits of seconds hold.
func TestAnIntervalTakesTheReferencesUnits(t *testing.T) {
	day := 24 * time.Hour
	for in, want := range map[string]time.Duration{
		"": 0, "0": 0, "90": 90 * time.Second, "90s": 90 * time.Second, "45 secs": 45 * time.Second,
		"2 seconds": 2 * time.Second, "5m": 5 * time.Minute, "5 mins": 5 * time.Minute, "3 minutes": 3 * time.Minute,
		"12h": 12 * time.Hour, "1 hour": time.Hour, "10d": 10 * day, "30 days": 30 * day, "2w": 14 * day,
		"1 week": 7 * day, "3000ms": 3 * time.Second, "4000 msecs": 4 * time.Second, " 7d ": 7 * day, "1D": day,
	} {
		got, err := ParseInterval(in)
		if err != nil || got != want {
			t.Errorf("%q reads %v (%v), want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"1y", "2 months", "1mo", "1.5d", "-1d", "d", "10 dayz", "1500ms", "999999999999w", "5x"} {
		if got, err := ParseInterval(in); err == nil {
			t.Errorf("%q reads %v, want a refusal", in, got)
		}
	}
}

func mailboxConfig(ns string) string {
	return "mode: single\nnamespaces:\n" + ns
}

const aePersonalNS = "  - type: personal\n    prefix: \"\"\n    separator: \"/\"\n    inbox: true\n"

// Load takes a rule as the mailboxes block writes it and hands it to the
// sessions, and refuses one it cannot honour, naming the folder.
func TestAFolderRuleIsReadOrRefusedAtLoad(t *testing.T) {
	cfg, err := loadYAML(t, mailboxConfig(aePersonalNS+`    mailboxes:
      Trash: { auto: subscribe, special_use: "\\Trash", autoexpunge: 30d }
      "Arch*": { autoexpunge_max_mails: 500 }
`))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.PersonalAutoMailboxes()
	if got["Trash"].Autoexpunge != 30*24*time.Hour || got["Arch*"].AutoexpungeMaxMails != 500 || got["Arch*"].Auto != "no" {
		t.Errorf("the sessions read %+v", got)
	}
	if cfg.Storage.AutoexpungeRenameStampSkew != 60 {
		t.Errorf("autoexpunge_rename_stamp_skew left out reads %d, want 60", cfg.Storage.AutoexpungeRenameStampSkew)
	}
	if c, err := loadYAML(t, "mode: single\nstorage:\n  autoexpunge_rename_stamp_skew: 0\n"); err != nil || c.Storage.AutoexpungeRenameStampSkew != 0 {
		t.Errorf("a skew of 0 loaded as %v (%v), want 0", c, err)
	}
	if _, err := loadYAML(t, "mode: single\nstorage:\n  autoexpunge_rename_stamp_skew: -1\n"); err == nil || !strings.Contains(err.Error(), "storage.autoexpunge_rename_stamp_skew -1") {
		t.Errorf("a negative skew loaded: %v", err)
	}
	if cfg.Storage.AutoexpungeBatch != 1000 {
		t.Errorf("autoexpunge_batch left out reads %d, want 1000", cfg.Storage.AutoexpungeBatch)
	}
	for name, tc := range map[string]struct{ ns, want string }{
		"unit":      {aePersonalNS + "    mailboxes:\n      Trash: { autoexpunge: 1y }\n", `mailbox "Trash" autoexpunge`},
		"count":     {aePersonalNS + "    mailboxes:\n      Trash: { autoexpunge_max_mails: -1 }\n", "autoexpunge_max_mails -1"},
		"mask made": {aePersonalNS + "    mailboxes:\n      \"Arch*\": { auto: create, autoexpunge: 1d }\n", "is a mask"},
		"virtual": {aePersonalNS + `  - type: personal
    prefix: "Virtual/"
    separator: "/"
    mail_driver: virtual
    mail_path: /tmp/v
    mailboxes:
      All: { autoexpunge: 1d }
`, "virtual mailbox holds no messages"},
	} {
		if _, err := loadYAML(t, mailboxConfig(tc.ns)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: load answered %v, want %q", name, err, tc.want)
		}
	}
	if _, err := loadYAML(t, "mode: single\nstorage:\n  autoexpunge_batch: 0\n"); err == nil || !strings.Contains(err.Error(), "storage.autoexpunge_batch") {
		t.Errorf("a batch of 0 loaded: %v", err)
	}
}
