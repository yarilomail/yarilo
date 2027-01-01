package config

import (
	"fmt"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// setLockTimeDefaults puts the locks' defaults into c from locktimes.Defaults,
// the one place they are written.
func setLockTimeDefaults(c *Config) {
	d := locktimes.Defaults()
	sec := func(v time.Duration) int { return int(v / time.Second) }
	ms := func(v time.Duration) int { return int(v / time.Millisecond) }
	c.Storage.MailLockTTL, c.Storage.MailLockWait = sec(d.MailTTL), sec(d.MailWait)
	c.Storage.MaildirUIDListLockWait = sec(d.MaildirUIDListWait)
	c.Storage.MaildirCryptSwapLockWait = sec(d.MaildirCryptSwapWait)
	c.Storage.IndexStumpLockWaitMs = ms(d.IndexStumpWait)
	c.Storage.IndexLogLockWait = sec(d.IndexLogWait)
	c.Storage.IndexGUIDRebuildLockWait = sec(d.IndexGUIDRebuildWait)
	c.Threading.ThreadingLockTTL = sec(d.ThreadTTL)
	c.Threading.ThreadingLockWait = sec(d.ThreadWait)
	c.Threading.ThreadingLockTimeout = sec(d.ThreadTimeout)
	c.Threading.ThreadingMergeLockWaitMs = ms(d.ThreadMergeWait)
	c.Sieve.ScriptsLockTTL, c.Sieve.ScriptsLockWait = sec(d.SieveScriptsTTL), sec(d.SieveScriptsWait)
	c.Protocol.JMAP.LockTTL, c.Protocol.JMAP.LockWait = sec(d.JMAPTTL), sec(d.JMAPWait)
	c.BackendAPI.IndexRebuildLockTTL, c.BackendAPI.IndexRebuildLockWait = sec(d.IndexRebuildTTL), sec(d.IndexRebuildWait)
	c.FTS.IndexLockTTL, c.FTS.IndexLockWait = sec(d.FTSIndexTTL), sec(d.FTSIndexWait)
	c.BackendAPI.CryptJobLockTTL, c.BackendAPI.CryptJobLockWait = sec(d.CryptJobTTL), sec(d.CryptJobWait)
	c.BackendAPI.UserLockTTL, c.BackendAPI.UserLockWait = sec(d.UserTTL), sec(d.UserWait)
	c.Storage.MdboxRebuildLockTTL, c.Storage.MdboxRebuildLockWait = sec(d.MdboxRebuildTTL), sec(d.MdboxRebuildWait)
	c.Storage.VirtualSyncLockTTL, c.Storage.VirtualSyncLockWait = sec(d.VirtualSyncTTL), sec(d.VirtualSyncWait)
	c.DictService.DictFileLockWait = sec(d.DictFileWait)
	c.Threading.ThreadingBackfillTimeout = sec(d.ThreadBackfillTimeout)
	c.Threading.ThreadingLateLockWaitMs = ms(d.ThreadLateWait)
	c.Threading.ThreadingLateMax = d.ThreadLateMax
	c.LocksClient.DefaultWait = sec(d.DefaultWait)
	c.LocksClient.BusyBackoffMaxMs = ms(d.BusyBackoffMax)
	c.LocksClient.BusyBackoffMinMs = ms(d.BusyBackoffMin)
	c.LocksService.WaitBackstopMs = ms(d.WaitBackstop)
	c.LocksService.WakePingMs = ms(d.WakePing)
	c.LocksService.WakeRetryMs = ms(d.WakeRetry)
}

// LockTimes are the configured leases and waits.
func (c *Config) LockTimes() locktimes.Times {
	sec := func(v int) time.Duration { return time.Duration(v) * time.Second }
	ms := func(v int) time.Duration { return time.Duration(v) * time.Millisecond }
	return locktimes.Times{
		MailTTL: sec(c.Storage.MailLockTTL), MailWait: sec(c.Storage.MailLockWait),
		MaildirUIDListWait:    sec(c.Storage.MaildirUIDListLockWait),
		MaildirCryptSwapWait:  sec(c.Storage.MaildirCryptSwapLockWait),
		IndexStumpWait:        ms(c.Storage.IndexStumpLockWaitMs),
		IndexLogWait:          sec(c.Storage.IndexLogLockWait),
		IndexGUIDRebuildWait:  sec(c.Storage.IndexGUIDRebuildLockWait),
		ThreadTTL:             sec(c.Threading.ThreadingLockTTL),
		ThreadWait:            sec(c.Threading.ThreadingLockWait),
		ThreadTimeout:         sec(c.Threading.ThreadingLockTimeout),
		ThreadMergeWait:       ms(c.Threading.ThreadingMergeLockWaitMs),
		SieveScriptsTTL:       sec(c.Sieve.ScriptsLockTTL),
		SieveScriptsWait:      sec(c.Sieve.ScriptsLockWait),
		JMAPTTL:               sec(c.Protocol.JMAP.LockTTL),
		JMAPWait:              sec(c.Protocol.JMAP.LockWait),
		IndexRebuildTTL:       sec(c.BackendAPI.IndexRebuildLockTTL),
		IndexRebuildWait:      sec(c.BackendAPI.IndexRebuildLockWait),
		FTSIndexTTL:           sec(c.FTS.IndexLockTTL),
		FTSIndexWait:          sec(c.FTS.IndexLockWait),
		CryptJobTTL:           sec(c.BackendAPI.CryptJobLockTTL),
		CryptJobWait:          sec(c.BackendAPI.CryptJobLockWait),
		UserTTL:               sec(c.BackendAPI.UserLockTTL),
		UserWait:              sec(c.BackendAPI.UserLockWait),
		MdboxRebuildTTL:       sec(c.Storage.MdboxRebuildLockTTL),
		MdboxRebuildWait:      sec(c.Storage.MdboxRebuildLockWait),
		VirtualSyncTTL:        sec(c.Storage.VirtualSyncLockTTL),
		VirtualSyncWait:       sec(c.Storage.VirtualSyncLockWait),
		DictFileWait:          sec(c.DictService.DictFileLockWait),
		ThreadBackfillTimeout: sec(c.Threading.ThreadingBackfillTimeout),
		ThreadLateWait:        ms(c.Threading.ThreadingLateLockWaitMs),
		ThreadLateMax:         c.Threading.ThreadingLateMax,
		WaitDeadlineMargin:    sec(c.LocksClient.WaitDeadlineMargin),
		DefaultWait:           sec(c.LocksClient.DefaultWait),
		BusyBackoffMax:        ms(c.LocksClient.BusyBackoffMaxMs),
		BusyBackoffMin:        ms(c.LocksClient.BusyBackoffMinMs),
		WaitBackstop:          ms(c.LocksService.WaitBackstopMs),
		WakePing:              ms(c.LocksService.WakePingMs),
		WakeRetry:             ms(c.LocksService.WakeRetryMs),
	}
}

// checkLockTimes refuses a pair whose order would let a lock fail its waiter:
// each rule names both keys.
func checkLockTimes(c *Config) error {
	s, th := c.Storage, c.Threading
	switch {
	case s.MailLockWait <= s.MailLockTTL:
		return fmt.Errorf("config: storage.mail_lock_wait %d must exceed storage.mail_lock_ttl %d, so a waiter outlasts a holder that died",
			s.MailLockWait, s.MailLockTTL)
	case th.ThreadingLockWait >= th.ThreadingLockTimeout:
		return fmt.Errorf("config: threading.threading_lock_wait %d must stay below threading.threading_lock_timeout %d, the step it waits inside",
			th.ThreadingLockWait, th.ThreadingLockTimeout)
	case time.Duration(th.ThreadingMergeLockWaitMs)*time.Millisecond >= time.Duration(th.ThreadingLockWait)*time.Second:
		return fmt.Errorf("config: threading.threading_merge_lock_wait_ms %d must stay below threading.threading_lock_wait %d s",
			th.ThreadingMergeLockWaitMs, th.ThreadingLockWait)
	case time.Duration(th.ThreadingLateLockWaitMs)*time.Millisecond >= time.Duration(th.ThreadingLockWait)*time.Second:
		return fmt.Errorf("config: threading.threading_late_lock_wait_ms %d must stay below threading.threading_lock_wait %d s, so a read never waits longer than a write",
			th.ThreadingLateLockWaitMs, th.ThreadingLockWait)
	case c.Sieve.ScriptsLockWait >= c.Sieve.ScriptsLockTTL:
		return fmt.Errorf("config: sieve.sieve_scripts_lock_wait %d must stay below sieve.sieve_scripts_lock_ttl %d, so a script command answers before a holder that died would",
			c.Sieve.ScriptsLockWait, c.Sieve.ScriptsLockTTL)
	case c.BackendAPI.UserLockWait <= c.BackendAPI.UserLockTTL:
		return fmt.Errorf("config: backend_api.user_lock_wait %d must exceed backend_api.user_lock_ttl %d, so a waiter outlasts a command that died",
			c.BackendAPI.UserLockWait, c.BackendAPI.UserLockTTL)
	case c.BackendAPI.CryptJobLockWait <= c.BackendAPI.CryptJobLockTTL:
		return fmt.Errorf("config: backend_api.crypt_job_lock_wait %d must exceed backend_api.crypt_job_lock_ttl %d, so a waiter outlasts a job that died",
			c.BackendAPI.CryptJobLockWait, c.BackendAPI.CryptJobLockTTL)
	case s.MdboxRebuildLockWait <= s.MdboxRebuildLockTTL:
		return fmt.Errorf("config: storage.mdbox_rebuild_lock_wait %d must exceed storage.mdbox_rebuild_lock_ttl %d, so a waiter outlasts a rebuild that died",
			s.MdboxRebuildLockWait, s.MdboxRebuildLockTTL)
	case c.BackendRegister.ReconnectBackoffMinMs > c.BackendRegister.ReconnectBackoffMaxMs:
		return fmt.Errorf("config: backend_register.reconnect_backoff_min_ms %d must not be above backend_register.reconnect_backoff_max_ms %d, the pause it doubles up to",
			c.BackendRegister.ReconnectBackoffMinMs, c.BackendRegister.ReconnectBackoffMaxMs)
	case c.LocksClient.BusyBackoffMinMs > c.LocksClient.BusyBackoffMaxMs:
		return fmt.Errorf("config: locks_client.locks_client_busy_backoff_min_ms %d must not be above locks_client.locks_client_busy_backoff_max_ms %d, the pause it doubles up to",
			c.LocksClient.BusyBackoffMinMs, c.LocksClient.BusyBackoffMaxMs)
	case c.BackendAPI.IndexRebuildLockWait <= s.MailLockTTL:
		return fmt.Errorf("config: backend_api.index_rebuild_lock_wait %d must exceed storage.mail_lock_ttl %d, the lease of the sessions it waits on",
			c.BackendAPI.IndexRebuildLockWait, s.MailLockTTL)
	}
	return nil
}
