package warden

import (
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// Tuning is the warden server's times and sizes, from warden_service.*.
type Tuning struct {
	PenaltyDecay     time.Duration
	MaxPenalty       int
	SessionTTL       time.Duration
	SweepInterval    time.Duration
	RedisOpTimeout   time.Duration
	ScanCount        int
	SubscriberOutbox int
}

// TuningFrom reads the warden_service section and, from auth.penalty.delays,
// the count cap and the entry's life; the loader has refused a value that is
// not positive.
func TuningFrom(cfg *config.Config) Tuning {
	c, p := cfg.WardenService, cfg.Auth.Penalty
	return Tuning{
		PenaltyDecay:     time.Duration(p.Decay()) * time.Second,
		MaxPenalty:       p.MaxCount(),
		SessionTTL:       time.Duration(c.SessionTTL) * time.Second,
		SweepInterval:    time.Duration(c.SweepInterval) * time.Second,
		RedisOpTimeout:   time.Duration(c.RedisOpTimeout) * time.Second,
		ScanCount:        c.RedisScanCount,
		SubscriberOutbox: c.SubscriberOutbox,
	}
}
