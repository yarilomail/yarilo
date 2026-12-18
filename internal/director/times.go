package director

import (
	"fmt"
	"reflect"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Times are the director's own time bounds. Each comes from the config and
// must be positive; the director has no value of its own for any of them.
type Times struct {
	BackendSyncCooldown     time.Duration // least time between two snapshot pulls on one ring connection
	BackendTombTTL          time.Duration // how long a removed backend blocks a stale snapshot, on top of backend_expire
	FlushWaitDelay          time.Duration // how long a killed flush hook may still hold its output pipes
	KickBatchPause          time.Duration // pause between two kick batches
	PeerReconnectBackoffMin time.Duration // first wait before the seeds are polled again
	PeerReconnectBackoffMax time.Duration // the wait doubles up to this
	PeerReconnectFirstWait  time.Duration // wait after a seed answered with this director itself
	RepeatErrorLogEvery     time.Duration // least time between two log lines for one unknown command or event
	PeerDialTimeout         time.Duration // dial to a ring peer
	DialBackTimeout         time.Duration // the whole dial-back exchange
	PeerFetchTimeout        time.Duration // admin API read of a peer's ring status
	PeerReadDeadline        time.Duration // a joining peer's answer to the challenge
	PeerWriteDeadline       time.Duration // one line or PING to a ring peer
	PeerQuitWriteDeadline   time.Duration // the QUIT before a deliberate close
	Tick                    time.Duration // least period of the refresh and expiry passes, and the pause between ring retries
	UserKillTickMin         time.Duration // least period of the user-kill sweep
	PeerProbeTimeout        time.Duration // one probe of a neighbour whose connection dropped
}

// ConfigTimes reads the director's time bounds from a loaded config.
func ConfigTimes(cfg *config.Config) Times {
	d := cfg.DirectorService
	s := func(n int) time.Duration { return time.Duration(n) * time.Second }
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	return Times{
		BackendSyncCooldown:     s(d.BackendSyncCooldown),
		BackendTombTTL:          s(d.BackendTombTTL),
		FlushWaitDelay:          s(d.FlushWaitDelay),
		KickBatchPause:          ms(d.KickBatchPauseMs),
		PeerReconnectBackoffMin: s(d.PeerReconnectBackoffMin),
		PeerReconnectBackoffMax: s(d.PeerReconnectBackoffMax),
		PeerReconnectFirstWait:  ms(d.PeerReconnectFirstWaitMs),
		RepeatErrorLogEvery:     s(cfg.General.RepeatErrorLogEvery),
		PeerDialTimeout:         s(d.PeerDialTimeout),
		DialBackTimeout:         s(d.DialBackTimeout),
		PeerFetchTimeout:        s(d.PeerFetchTimeout),
		PeerReadDeadline:        s(d.PeerReadDeadline),
		PeerWriteDeadline:       s(d.PeerWriteDeadline),
		PeerQuitWriteDeadline:   s(d.PeerQuitWriteDeadline),
		Tick:                    ms(d.TickMs),
		UserKillTickMin:         ms(d.UserKillTickMinMs),
		PeerProbeTimeout:        ms(d.PeerProbeTimeoutMs),
	}
}

// check names the first bound that is not positive.
func (t Times) check() error {
	v := reflect.ValueOf(t)
	for i := range v.NumField() {
		if d := time.Duration(v.Field(i).Int()); d <= 0 {
			return fmt.Errorf("director: Times.%s is %v; it must come from the config", v.Type().Field(i).Name, d)
		}
	}
	return nil
}

// Limits are the director's own counts and limits. Each comes from the config
// and must be positive; the director has no value of its own for any of them.
type Limits struct {
	PeerDialAttempts         int // dials of the right neighbour before it is skipped as dead
	PeerProbeAttempts        int // probes of a neighbour whose connection dropped
	BackendSyncMismatchTicks int // anti-entropy ticks a backend-set mismatch must last before a pull
	RingSeenWindow           int // ring events remembered per generation to drop duplicates
	DomainAssignAttempts     int // picks under the domain policy when a move races the claim
	BackendDefaultVhosts     int // ring weight of a backend that names none
}

// ConfigLimits reads the director's counts and limits from a loaded config.
func ConfigLimits(cfg *config.Config) Limits {
	d := cfg.DirectorService
	return Limits{
		PeerDialAttempts:         d.PeerDialAttempts,
		PeerProbeAttempts:        d.PeerProbeAttempts,
		BackendSyncMismatchTicks: d.BackendSyncMismatchTicks,
		RingSeenWindow:           d.RingSeenWindow,
		DomainAssignAttempts:     d.DomainAssignAttempts,
		BackendDefaultVhosts:     d.BackendDefaultVhosts,
	}
}

// check names the first limit that is not positive.
func (l Limits) check() error {
	v := reflect.ValueOf(l)
	for i := range v.NumField() {
		if n := v.Field(i).Int(); n <= 0 {
			return fmt.Errorf("director: Limits.%s is %d; it must come from the config", v.Type().Field(i).Name, n)
		}
	}
	return nil
}
