package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// message/save gets the delivery's wiring from the config: the quota engine,
// its policy and size bound, the FTS autoindex and the thread recorder. The
// warner and the clone are QuotaServices', tested with it.
func TestSaveConfigFollowsTheConfig(t *testing.T) {
	cfg := config.Defaults()
	cfg.Quota.Enabled = true
	cfg.Quota.MailSize = "10M"
	cfg.FTS.Autoindex = true
	cfg.Threading.Enabled = true
	got, closeSave, err := saveConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSave()
	if !got.Quota.Engine || got.Quota.MailSize != 10<<20 || !reflect.DeepEqual(got.Quota.Policy, cfg.Quota.QuotaPolicy()) {
		t.Errorf("quota %+v, want the engine on with a 10M bound and the configured policy", got.Quota)
	}
	if !got.FTSAutoindex || got.Threads == nil {
		t.Errorf("autoindex %v, threads %v; want both from the config", got.FTSAutoindex, got.Threads)
	}

	cfg.Quota.Enabled, cfg.Threading.Enabled = false, false
	got, closeOff, err := saveConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeOff()
	if got.Quota.Engine || got.Threads != nil {
		t.Errorf("with both off: engine %v, threads %v", got.Quota.Engine, got.Threads)
	}
}

// The welcome texts come with the wiring: off with no file, refused at start
// when the default is not there, else read from the configured path.
func TestWriteWiringLoadsTheWelcome(t *testing.T) {
	cfg := config.Defaults()
	_, texts, closeOff, err := writeWiring(cfg, nil)
	if err != nil || texts != nil {
		t.Fatalf("no welcome file: %v, %v", texts, err)
	}
	closeOff()
	dir := t.TempDir()
	cfg.Welcome.MessageFile = filepath.Join(dir, "%d.eml")
	if _, _, closeNone, err := writeWiring(cfg, nil); err == nil || !strings.Contains(err.Error(), "welcome_message_file") {
		t.Errorf("no default: %v, want the start refused", err)
	} else {
		closeNone()
	}
	if err := os.WriteFile(filepath.Join(dir, "default.eml"), []byte("Subject: Welcome\n\nHello %u.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, texts, closeOn, err := writeWiring(cfg, nil)
	if err != nil || texts == nil {
		t.Fatalf("with a default: %v, %v", texts, err)
	}
	defer closeOn()
	if names, err := texts.List(); err != nil || len(names) != 1 || names[0] != "default" {
		t.Errorf("List = %v, %v", names, err)
	}
}
