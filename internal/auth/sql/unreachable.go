package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

// lookupTimeout bounds one login's query. It is a safety bound, not a knob: a
// healthy lookup takes milliseconds, and a database the network lost must fail
// well inside the caller's 5 s VERIFY wait, so an expired cache entry can still
// answer. Without it a dropped connection waits for the kernel's TCP timeout.
const lookupTimeout = 3 * time.Second

// reachErr marks err as protocol.ErrUnreachable when the database gave no
// answer, so an expired cache entry may answer the login; any other error is
// returned as it is. A query the server ran and refused, or a row that cannot
// be used, is an answer.
func reachErr(err error) error {
	if err == nil || !unreachable(err) {
		return err
	}
	return fmt.Errorf("%w: %w", protocol.ErrUnreachable, err)
}

// unreachable reports a failure to reach the database: a network or timeout
// error, a connection the driver lost, or a server that says it cannot serve
// (too many connections, shutting down, a statement timed out).
func unreachable(err error) bool {
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		errors.Is(err, driver.ErrBadConn), errors.Is(err, sql.ErrConnDone),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, mysql.ErrInvalidConn), errors.As(err, &ne):
		return true
	}
	var me *mysql.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1040, // too many connections
			1053, // server shutdown in progress
			1927, // connection was killed
			3024: // statement exceeded max_execution_time
			return true
		}
		return false
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return true
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		// Class 08 is a connection exception; the rest are a server that
		// cannot serve now or a statement it cancelled on a timeout.
		return strings.HasPrefix(pe.Code, "08") ||
			pe.Code == "57P01" || pe.Code == "57P02" || pe.Code == "57P03" ||
			pe.Code == "53300" || pe.Code == "57014"
	}
	return false
}
