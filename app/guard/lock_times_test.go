package guard_test

import (
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// The chart's lock keys render to the times a process has with no config,
// and a value set in the chart reaches the process.
func TestTheChartLockKeysReachTheProcess(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "{}\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if got, want := loadRendered(t, out).LockTimes(), locktimes.Defaults(); got != want {
		t.Errorf("chart defaults render to %+v\nwant locktimes.Defaults() %+v", got, want)
	}

	out, err = renderWith(t, `
storage:
  mail_lock_ttl: 31
  mail_lock_wait: 36
  maildir_uidlist_lock_wait: 11
  maildir_crypt_swap_lock_wait: 3
  index_stump_lock_wait_ms: 501
  index_log_lock_wait: 12
  index_guid_rebuild_lock_wait: 61
  mdbox_rebuild_lock_ttl: 91
  mdbox_rebuild_lock_wait: 96
  virtual_sync_lock_ttl: 32
  virtual_sync_lock_wait: 13
components:
  backend:
    threading:
      lock_ttl: 16
      lock_wait: 3
      lock_timeout: 11
      merge_lock_wait_ms: 101
      backfill_timeout: 1801
      late_lock_wait_ms: 1001
      late_max: 65
  backendAPI:
    index_rebuild_lock_ttl: 92
    index_rebuild_lock_wait: 62
    crypt_job_lock_ttl: 63
    crypt_job_lock_wait: 81
    user_lock_ttl: 37
    user_lock_wait: 39
  dict:
    file_lock_wait: 33
  locks:
    client:
      wait_deadline_margin: 6
      default_wait: 31
      busy_backoff_max_ms: 101
      busy_backoff_min_ms: 2
    service:
      wait_backstop_ms: 1001
      wake_ping_ms: 15001
      wake_retry_ms: 101
protocol:
  jmap:
    jmap_lock_ttl: 17
    jmap_lock_wait: 14
sieve:
  sieve_scripts_lock_ttl: 6
  sieve_scripts_lock_wait: 4
fts:
  fts_index_lock_ttl: 301
  fts_index_lock_wait: 34
`)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	s, ms := time.Second, time.Millisecond
	want := locktimes.Times{
		MailTTL: 31 * s, MailWait: 36 * s, MaildirUIDListWait: 11 * s, MaildirCryptSwapWait: 3 * s,
		IndexStumpWait: 501 * ms, IndexLogWait: 12 * s, IndexGUIDRebuildWait: 61 * s,
		MdboxRebuildTTL: 91 * s, MdboxRebuildWait: 96 * s, VirtualSyncTTL: 32 * s, VirtualSyncWait: 13 * s,
		ThreadTTL: 16 * s, ThreadWait: 3 * s, ThreadTimeout: 11 * s, ThreadMergeWait: 101 * ms, ThreadBackfillTimeout: 1801 * s,
		ThreadLateWait: 1001 * ms, ThreadLateMax: 65,
		UserTTL: 37 * s, UserWait: 39 * s,
		IndexRebuildTTL: 92 * s, IndexRebuildWait: 62 * s, CryptJobTTL: 63 * s, CryptJobWait: 81 * s,
		DictFileWait: 33 * s, JMAPTTL: 17 * s, JMAPWait: 14 * s, SieveScriptsTTL: 6 * s, SieveScriptsWait: 4 * s,
		FTSIndexTTL: 301 * s, FTSIndexWait: 34 * s,
		WaitDeadlineMargin: 6 * s, DefaultWait: 31 * s, BusyBackoffMax: 101 * ms, BusyBackoffMin: 2 * ms,
		WaitBackstop: 1001 * ms, WakePing: 15001 * ms, WakeRetry: 101 * ms,
	}
	if got := loadRendered(t, out).LockTimes(); got != want {
		t.Errorf("chart values render to %+v\nwant %+v", got, want)
	}
}
