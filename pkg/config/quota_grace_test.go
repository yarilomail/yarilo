package config

import (
	"strings"
	"testing"
)

// quota_storage_grace, and its alias quota_grace, take a size or a percentage
// of the effective limit; a value that is neither stops the load with the key's
// name, where a size that did not parse used to be no grace in silence.
func TestQuotaGraceTakesASizeOrAPercentage(t *testing.T) {
	for _, key := range []string{"quota_storage_grace", "quota_grace"} {
		for _, r := range []struct {
			value   string
			bytes   int64
			percent int
		}{{"10M", 10 << 20, 0}, {"10%", 0, 10}, {"100%", 0, 100}} {
			cfg, err := loadYAML(t, "quota:\n  "+key+": \""+r.value+"\"\n")
			if err != nil {
				t.Fatalf("%s: %s: %v", key, r.value, err)
			}
			p := cfg.Quota.QuotaPolicy()
			if p.StorageGrace != r.bytes || p.StorageGracePercent != r.percent {
				t.Errorf("%s: %s gave %d bytes, %d%%; want %d, %d%%", key, r.value, p.StorageGrace, p.StorageGracePercent, r.bytes, r.percent)
			}
		}
		for _, bad := range []string{"0%", "150%", "2.5%", "10%M", "10X"} {
			_, err := loadYAML(t, "quota:\n  "+key+": \""+bad+"\"\n")
			if err == nil || !strings.Contains(err.Error(), "quota.quota_storage_grace") {
				t.Errorf("%s: %q loaded or was refused without the key's name: %v", key, bad, err)
			}
		}
	}
	if p := Defaults().Quota.QuotaPolicy(); p.StorageGrace != 10<<20 || p.StorageGracePercent != 0 {
		t.Errorf("the default grace is %d bytes, %d%%; want 10M", p.StorageGrace, p.StorageGracePercent)
	}
}
