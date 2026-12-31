package config

import (
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// The defaults of the lock keys are the lock times a process runs with
// before any config is loaded: one source, two readers.
func TestTheLockKeyDefaultsAreTheLockTimeDefaults(t *testing.T) {
	if got, want := Defaults().LockTimes(), locktimes.Defaults(); got != want {
		t.Errorf("Defaults().LockTimes() = %+v\nwant locktimes.Defaults() = %+v", got, want)
	}
}

// A loaded config hands its lock times to every lock site of the process.
func TestLoadSetsTheProcessLockTimes(t *testing.T) {
	t.Cleanup(func() { locktimes.Set(locktimes.Defaults()) })
	cfg, err := loadYAML(t, `
storage:
  mail_lock_ttl: 41
  mail_lock_wait: 47
  index_stump_lock_wait_ms: 700
threading:
  threading_lock_ttl: 19
  threading_merge_lock_wait_ms: 300
  threading_late_lock_wait_ms: 700
  threading_late_max: 9
protocol:
  jmap:
    jmap_lock_wait: 3
fts:
  fts_index_lock_ttl: 61
dict_service:
  dict_file_lock_wait: 9
sieve:
  sieve_scripts_lock_wait: 2
locks_client:
  locks_client_default_wait: 11
  locks_client_busy_backoff_max_ms: 40
  locks_client_busy_backoff_min_ms: 3
locks_service:
  locks_service_wait_backstop_ms: 1200
  locks_service_wake_ping_ms: 9000
  locks_service_wake_retry_ms: 70
`)
	if err != nil {
		t.Fatal(err)
	}
	got := locktimes.Get()
	if got != cfg.LockTimes() {
		t.Fatalf("process lock times %+v, want the loaded %+v", got, cfg.LockTimes())
	}
	for name, pair := range map[string][2]time.Duration{
		"mail ttl":       {got.MailTTL, 41 * time.Second},
		"mail wait":      {got.MailWait, 47 * time.Second},
		"stump wait":     {got.IndexStumpWait, 700 * time.Millisecond},
		"thread ttl":     {got.ThreadTTL, 19 * time.Second},
		"merge wait":     {got.ThreadMergeWait, 300 * time.Millisecond},
		"jmap wait":      {got.JMAPWait, 3 * time.Second},
		"fts ttl":        {got.FTSIndexTTL, 61 * time.Second},
		"dict file wait": {got.DictFileWait, 9 * time.Second},
		"sieve wait":     {got.SieveScriptsWait, 2 * time.Second},
		"late read wait": {got.ThreadLateWait, 700 * time.Millisecond},
		"late read max":  {time.Duration(got.ThreadLateMax), 9},
		"default wait":   {got.DefaultWait, 11 * time.Second},
		"busy backoff":   {got.BusyBackoffMax, 40 * time.Millisecond},
		"busy first":     {got.BusyBackoffMin, 3 * time.Millisecond},
		"wait backstop":  {got.WaitBackstop, 1200 * time.Millisecond},
		"wake ping":      {got.WakePing, 9 * time.Second},
		"wake retry":     {got.WakeRetry, 70 * time.Millisecond},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: %v, want %v", name, pair[0], pair[1])
		}
	}
}

// Each order rule refuses its pair at load and names both keys.
func TestALockPairOutOfOrderIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		keys       []string
	}{
		{"mail wait not above ttl", "storage:\n  mail_lock_ttl: 30\n  mail_lock_wait: 30\n",
			[]string{"storage.mail_lock_wait", "storage.mail_lock_ttl"}},
		{"sieve wait not below its lease", "sieve:\n  sieve_scripts_lock_wait: 5\n  sieve_scripts_lock_ttl: 5\n",
			[]string{"sieve_scripts_lock_wait", "sieve_scripts_lock_ttl"}},
		{"thread wait not below timeout", "threading:\n  threading_lock_wait: 10\n  threading_lock_timeout: 10\n",
			[]string{"threading_lock_wait", "threading_lock_timeout"}},
		{"merge wait not below thread wait", "threading:\n  threading_lock_wait: 2\n  threading_merge_lock_wait_ms: 2000\n",
			[]string{"threading_merge_lock_wait_ms", "threading_lock_wait"}},
		{"late read wait not below thread wait", "threading:\n  threading_lock_wait: 2\n  threading_late_lock_wait_ms: 2000\n",
			[]string{"threading_late_lock_wait_ms", "threading_lock_wait"}},
		{"user lock wait not above ttl", "backend_api:\n  user_lock_ttl: 30\n  user_lock_wait: 30\n",
			[]string{"user_lock_wait", "user_lock_ttl"}},
		{"crypt job wait not above ttl", "backend_api:\n  crypt_job_lock_ttl: 60\n  crypt_job_lock_wait: 60\n",
			[]string{"crypt_job_lock_wait", "crypt_job_lock_ttl"}},
		{"mdbox rebuild wait not above ttl", "storage:\n  mdbox_rebuild_lock_ttl: 90\n  mdbox_rebuild_lock_wait: 90\n",
			[]string{"mdbox_rebuild_lock_wait", "mdbox_rebuild_lock_ttl"}},
		{"index rebuild wait not above the mail lease", "storage:\n  mail_lock_ttl: 30\nbackend_api:\n  index_rebuild_lock_wait: 30\n",
			[]string{"index_rebuild_lock_wait", "storage.mail_lock_ttl"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadYAML(t, tc.body)
			if err == nil {
				t.Fatal("loaded, want refused")
			}
			for _, k := range tc.keys {
				if !strings.Contains(err.Error(), k) {
					t.Errorf("error %q does not name %s", err, k)
				}
			}
		})
	}
}

// sieve_scripts_lock_wait defaults to 3 s, and an explicit 0 is kept: the
// lock does not wait.
func TestTheSieveLockWaitDefaultAndOff(t *testing.T) {
	t.Cleanup(func() { locktimes.Set(locktimes.Defaults()) })
	for _, tc := range []struct {
		name, yaml string
		want       time.Duration
	}{
		{"left out", "", 3 * time.Second},
		{"off", "sieve:\n  sieve_scripts_lock_wait: 0\n", 0},
	} {
		cfg, err := loadYAML(t, tc.yaml)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := cfg.LockTimes().SieveScriptsWait; got != tc.want {
			t.Errorf("%s: wait %v, want %v", tc.name, got, tc.want)
		}
	}
}
