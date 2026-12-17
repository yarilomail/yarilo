package protocol

import (
	"log/slog"
	"sync/atomic"
)

// The process logs an outage twice at Info, never per login: when it first
// answers a login from an expired entry, and when that backend answers again.
// Each login answered meanwhile is a Debug line.
var (
	passdbOutage atomic.Bool
	userdbOutage atomic.Bool
)

func outageFlag(kind string) *atomic.Bool {
	if kind == "userdb" {
		return &userdbOutage
	}
	return &passdbOutage
}

// noteOutageAnswer records that a login was answered from an expired entry
// because the kind's backend could not be reached.
func noteOutageAnswer(kind string, err error) {
	if outageFlag(kind).CompareAndSwap(false, true) {
		slog.Info("auth: "+kind+" unreachable; answering logins from expired cache entries",
			"kind", kind, "err", err)
	}
}

// noteBackendAnswers records that the kind's backend answered a lookup.
func noteBackendAnswers(kind string) {
	if outageFlag(kind).CompareAndSwap(true, false) {
		slog.Info("auth: "+kind+" answers again; expired cache entries no longer answer logins", "kind", kind)
	}
}
