package guard_test

import (
	"strings"
	"testing"
	"time"
)

// A rule written as a bare number of seconds reaches the loaded config as that
// many seconds, as does a rule written with a unit; the numeric keys this
// feature adds keep their full value through the template.
func TestAutoexpungeValuesReachTheConfigAsWritten(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, `
storage:
  autoexpunge_batch: 2500000
  autoexpunge_rename_stamp_skew: 3600000
namespaces:
  - type: personal
    prefix: ""
    separator: "/"
    inbox: true
    mailboxes:
      Trash:
        auto: "no"
        autoexpunge: 2592000
        autoexpunge_max_mails: 1500000
      Junk:
        auto: "no"
        autoexpunge: 2w
      Expiring:
        auto: "no"
        autoexpunge: "90"
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	cfg := loadRendered(t, out)
	if got := cfg.Storage.AutoexpungeBatch; got != 2500000 {
		t.Errorf("storage.autoexpunge_batch = %d, want 2500000", got)
	}
	if got := cfg.Storage.AutoexpungeRenameStampSkew; got != 3600000 {
		t.Errorf("storage.autoexpunge_rename_stamp_skew = %d, want 3600000", got)
	}
	mb := cfg.PersonalAutoMailboxes()
	for _, c := range []struct {
		folder string
		age    time.Duration
		max    uint32
	}{
		{"Trash", 2592000 * time.Second, 1500000},
		{"Junk", 14 * 24 * time.Hour, 0},
		{"Expiring", 90 * time.Second, 0},
	} {
		got, ok := mb[c.folder]
		if !ok {
			t.Errorf("%s: no rule in the loaded config", c.folder)
			continue
		}
		if got.Autoexpunge != c.age || got.AutoexpungeMaxMails != c.max {
			t.Errorf("%s: age %v, max %d; want %v, %d", c.folder, got.Autoexpunge, got.AutoexpungeMaxMails, c.age, c.max)
		}
	}
}

// A fraction of a second has no meaning for a rule: the render refuses it
// instead of cutting it.
func TestAFractionalAutoexpungeRefusesToRender(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, `
namespaces:
  - type: personal
    prefix: ""
    separator: "/"
    inbox: true
    mailboxes:
      Trash:
        auto: "no"
        autoexpunge: 90.5
`)
	if err == nil || !strings.Contains(string(out), "mailboxes.Trash.autoexpunge: 90.5 is not a whole number of seconds") {
		t.Fatalf("90.5 seconds rendered (err %v):\n%.400s", err, out)
	}
}
