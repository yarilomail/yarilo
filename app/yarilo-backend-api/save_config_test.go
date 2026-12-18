package main

import (
	"reflect"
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
