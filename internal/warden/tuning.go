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

// TuningFrom reads the warden_service section; the loader has refused a value
// that is not positive.
func TuningFrom(c config.WardenServiceConfig) Tuning {
	return Tuning{
		PenaltyDecay:     time.Duration(c.PenaltyDecay) * time.Second,
		MaxPenalty:       c.MaxPenalty,
		SessionTTL:       time.Duration(c.SessionTTL) * time.Second,
		SweepInterval:    time.Duration(c.SweepInterval) * time.Second,
		RedisOpTimeout:   time.Duration(c.RedisOpTimeout) * time.Second,
		ScanCount:        c.RedisScanCount,
		SubscriberOutbox: c.SubscriberOutbox,
	}
}
