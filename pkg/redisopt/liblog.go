package redisopt

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
)

// libLogOnce installs libLog before the first client: the library has one
// logger for the process, and setting it while a client logs is a race.
var libLogOnce sync.Once

// libLog takes the log of the Redis client library into the process's slog
// handler, so each line is one JSON object. A new master is INFO, the rest
// Debug: yarilo logs the failures that matter itself.
type libLog struct{}

func (libLog) Printf(ctx context.Context, format string, v ...any) {
	if ctx == nil {
		ctx = context.Background()
	}
	msg := fmt.Sprintf(format, v...)
	level := slog.LevelDebug
	if strings.HasPrefix(msg, "sentinel: new master") {
		level = slog.LevelInfo
	}
	slog.Default().Log(ctx, level, "redis client: "+msg)
}
