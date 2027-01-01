package guard_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/director"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The chart's director time and count keys render to what a process has with
// no config, and each value set in the chart reaches the director's Times and
// Limits.
func TestTheChartDirectorKeysReachTheProcess(t *testing.T) {
	t.Parallel()
	out, err := renderWith(t, "{}\n")
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	if got, want := director.ConfigTimes(loadRendered(t, out)), director.ConfigTimes(config.Defaults()); got != want {
		t.Errorf("chart defaults render to %+v\nwant the config's defaults %+v", got, want)
	}
	if got, want := director.ConfigLimits(loadRendered(t, out)), director.ConfigLimits(config.Defaults()); got != want {
		t.Errorf("chart limit defaults render to %+v\nwant the config's defaults %+v", got, want)
	}

	// Every key gets a value of its own, off its default, so a key wired to
	// the wrong field shows. The quit deadline stays at or below the write
	// deadline and the backoff minimum at or below its maximum.
	keys := []struct {
		key  string
		v    int
		unit time.Duration
	}{
		{"backend_sync_cooldown", 11, time.Second},
		{"backend_tomb_ttl", 301, time.Second},
		{"flush_wait_delay", 3, time.Second},
		{"kick_batch_pause_ms", 101, time.Millisecond},
		{"peer_reconnect_backoff_min", 4, time.Second},
		{"peer_reconnect_backoff_max", 31, time.Second},
		{"peer_reconnect_first_wait_ms", 501, time.Millisecond},
		{"peer_dial_timeout", 12, time.Second},
		{"dial_back_timeout", 13, time.Second},
		{"peer_fetch_timeout", 14, time.Second},
		{"peer_read_deadline", 15, time.Second},
		{"peer_write_deadline", 16, time.Second},
		{"peer_quit_write_deadline", 6, time.Second},
		{"tick_ms", 1001, time.Millisecond},
		{"user_kill_tick_min_ms", 102, time.Millisecond},
		{"peer_probe_timeout_ms", 2001, time.Millisecond},
	}
	var b strings.Builder
	b.WriteString("general:\n  repeat_error_log_every: 61\ncomponents:\n  director:\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "    %s: %d\n", k.key, k.v)
	}
	b.WriteString("    leave_flush_ms: 502\n    join_ready_wait: 17\n")
	for _, k := range limitKeys {
		fmt.Fprintf(&b, "    %s: %d\n", k.key, k.v)
	}
	if out, err = renderWith(t, b.String()); err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	cfg := loadRendered(t, out)
	d := func(i int) time.Duration { return time.Duration(keys[i].v) * keys[i].unit }
	want := director.Times{
		BackendSyncCooldown: d(0), BackendTombTTL: d(1), FlushWaitDelay: d(2), KickBatchPause: d(3),
		PeerReconnectBackoffMin: d(4), PeerReconnectBackoffMax: d(5), PeerReconnectFirstWait: d(6),
		RepeatErrorLogEvery: 61 * time.Second,
		PeerDialTimeout:     d(7), DialBackTimeout: d(8), PeerFetchTimeout: d(9), PeerReadDeadline: d(10),
		PeerWriteDeadline: d(11), PeerQuitWriteDeadline: d(12), Tick: d(13), UserKillTickMin: d(14),
		PeerProbeTimeout: d(15),
	}
	if got := director.ConfigTimes(cfg); got != want {
		t.Errorf("chart values render to %+v\nwant %+v", got, want)
	}
	wantLimits := director.Limits{
		PeerDialAttempts: limitKeys[0].v, PeerProbeAttempts: limitKeys[1].v, BackendSyncMismatchTicks: limitKeys[2].v,
		RingSeenWindow: limitKeys[3].v, DomainAssignAttempts: limitKeys[4].v, BackendDefaultVhosts: limitKeys[5].v,
	}
	if got := director.ConfigLimits(cfg); got != wantLimits {
		t.Errorf("chart limits render to %+v\nwant %+v", got, wantLimits)
	}
	if got := cfg.DirectorService.LeaveFlushMs; got != 502 {
		t.Errorf("leave_flush_ms renders to %d, want 502", got)
	}
	if got := cfg.DirectorService.JoinReadyWait; got != 17 {
		t.Errorf("join_ready_wait renders to %d, want 17", got)
	}
}

// limitKeys are the director's count keys, each set off its default.
var limitKeys = []struct {
	key string
	v   int
}{
	{"peer_dial_attempts", 5},
	{"peer_probe_attempts", 6},
	{"backend_sync_mismatch_ticks", 7},
	{"ring_seen_window", 4097},
	{"domain_assign_attempts", 8},
	{"backend_default_vhosts", 99},
}
