// Package locktimes holds every lock's lease and wait, set by the config
// loader; Defaults is the one place their defaults are written.
package locktimes

import (
	"sync/atomic"
	"time"
)

// Times are the leases and waits, by the lock that takes them.
type Times struct {
	// MailTTL and MailWait: the sdbox and mdbox folder locks, the mdbox map
	// lock, the message cache lock and the ACL file lock.
	MailTTL, MailWait time.Duration
	// MaildirUIDListWait: the maildir uidlist file lock, and the shared crypt
	// lock taken on it.
	MaildirUIDListWait time.Duration
	// MaildirCryptSwapWait: the maildir crypt swap lock.
	MaildirCryptSwapWait time.Duration
	// IndexStumpWait, IndexLogWait, IndexGUIDRebuildWait: the index's stump,
	// mutation log and GUID store rebuild locks.
	IndexStumpWait, IndexLogWait, IndexGUIDRebuildWait time.Duration
	// ThreadTTL, ThreadWait, ThreadTimeout, ThreadMergeWait: the account's
	// thread lock and its merge lock.
	ThreadTTL, ThreadWait, ThreadTimeout, ThreadMergeWait time.Duration
	// SieveScriptsTTL and SieveScriptsWait: the Sieve scripts lock, and the
	// index, vacation, duplicate and send-rate locks that share it.
	SieveScriptsTTL, SieveScriptsWait time.Duration
	// JMAPTTL and JMAPWait: the JMAP upload store and EmailSubmission locks.
	JMAPTTL, JMAPWait time.Duration
	// IndexRebuildTTL and IndexRebuildWait: the admin index rebuild's and cache
	// purge's hold on the folder lock.
	IndexRebuildTTL, IndexRebuildWait time.Duration
	// FTSIndexTTL and FTSIndexWait: a user's FTS index lock in yarilo-fts.
	FTSIndexTTL, FTSIndexWait time.Duration
	// CryptJobTTL and CryptJobWait: a user's crypt job lock, and the folder
	// locks the split takes under it.
	CryptJobTTL, CryptJobWait time.Duration
	// MdboxRebuildTTL and MdboxRebuildWait: the map lock an mdbox storage
	// rebuild holds.
	MdboxRebuildTTL, MdboxRebuildWait time.Duration
	// VirtualSyncTTL and VirtualSyncWait: a virtual folder's sync lock.
	VirtualSyncTTL, VirtualSyncWait time.Duration
	// DictFileWait: a file dict's writer's wait for the file's lock.
	DictFileWait time.Duration
	// ThreadBackfillTimeout: yarilo-migrate's deadline for one account's thread
	// rebuild under the thread lock.
	ThreadBackfillTimeout time.Duration
	// ThreadLateWait and ThreadLateMax: a read's wait for the thread lock and
	// the most messages it threads that a save left out.
	ThreadLateWait time.Duration
	ThreadLateMax  int
	// UserTTL and UserWait: the admin API's lock on one user's account, held
	// while it creates the account's structure.
	UserTTL, UserWait time.Duration
	// WaitDeadlineMargin: how long past its wait limit a waiting lock request
	// keeps its connection open for the answer.
	WaitDeadlineMargin time.Duration
	// DefaultWait: a queued acquire's wait when its caller names none.
	// BusyBackoffMax: the longest pause between tries on a non-queueing service.
	// BusyBackoffMin: the first such pause, doubled per try up to the max.
	DefaultWait, BusyBackoffMax, BusyBackoffMin time.Duration
	// WaitBackstop: how often yarilo-locks tries again for a queued waiter
	// when no release announcement came. WakePing: how long its release
	// subscription may be silent before it is pinged. WakeRetry: the pause
	// between its attempts to subscribe again after the connection broke.
	WaitBackstop, WakePing, WakeRetry time.Duration
}

// Defaults are the keys' defaults, the values the locks had as constants.
func Defaults() Times {
	return Times{
		MailTTL: 30 * time.Second, MailWait: 35 * time.Second,
		MaildirUIDListWait:   10 * time.Second,
		MaildirCryptSwapWait: 2 * time.Second,
		IndexStumpWait:       500 * time.Millisecond,
		IndexLogWait:         10 * time.Second,
		IndexGUIDRebuildWait: 60 * time.Second,
		ThreadTTL:            15 * time.Second, ThreadWait: 2 * time.Second,
		ThreadTimeout: 10 * time.Second, ThreadMergeWait: 100 * time.Millisecond,
		SieveScriptsTTL: 5 * time.Second, SieveScriptsWait: 3 * time.Second,
		JMAPTTL: 15 * time.Second, JMAPWait: 10 * time.Second,
		IndexRebuildTTL: 90 * time.Second, IndexRebuildWait: 60 * time.Second,
		FTSIndexTTL: 300 * time.Second, FTSIndexWait: 30 * time.Second,
		CryptJobTTL: 60 * time.Second, CryptJobWait: 80 * time.Second,
		MdboxRebuildTTL: 90 * time.Second, MdboxRebuildWait: 95 * time.Second,
		VirtualSyncTTL: 30 * time.Second, VirtualSyncWait: 10 * time.Second,
		DictFileWait:          30 * time.Second,
		ThreadBackfillTimeout: 1800 * time.Second,
		ThreadLateWait:        time.Second,
		ThreadLateMax:         64,
		UserTTL:               30 * time.Second,
		UserWait:              35 * time.Second,
		WaitDeadlineMargin:    5 * time.Second,
		DefaultWait:           30 * time.Second,
		BusyBackoffMax:        100 * time.Millisecond,
		BusyBackoffMin:        time.Millisecond,
		WaitBackstop:          time.Second,
		WakePing:              15 * time.Second,
		WakeRetry:             100 * time.Millisecond,
	}
}

// Renew is how often a held lock is renewed: a third of its lease, the rule
// locks.Take keeps for every lease.
func Renew(ttl time.Duration) time.Duration { return ttl / 3 }

var current atomic.Pointer[Times]

// Set makes t the process's times. The config loader calls it after its
// checks; a test sets its own.
func Set(t Times) { current.Store(&t) }

// Get answers the process's times; before any Set, Defaults.
func Get() Times {
	if t := current.Load(); t != nil {
		return *t
	}
	return Defaults()
}
