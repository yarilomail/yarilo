package sql

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
)

// A database that gave no answer is unreachable; a query it ran and refused
// is an answer, and an expired cache entry never stands in for it.
func TestReachErrMarksOnlyNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"dial refused", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{"deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), true},
		{"bad conn", driver.ErrBadConn, true},
		{"mysql too many connections", &mysql.MySQLError{Number: 1040}, true},
		{"mysql shutdown", &mysql.MySQLError{Number: 1053}, true},
		{"mysql syntax error", &mysql.MySQLError{Number: 1064}, false},
		{"mysql access denied", &mysql.MySQLError{Number: 1045}, false},
		{"pg connection failure", &pgconn.PgError{Code: "08006"}, true},
		{"pg too many connections", &pgconn.PgError{Code: "53300"}, true},
		{"pg undefined column", &pgconn.PgError{Code: "42703"}, false},
		{"plain error", errors.New("no such column"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := protocol.IsUnreachable(reachErr(tc.err)); got != tc.want {
				t.Errorf("unreachable = %v, want %v", got, tc.want)
			}
			if !errors.Is(reachErr(tc.err), tc.err) {
				t.Error("the cause is lost")
			}
		})
	}
	if reachErr(nil) != nil {
		t.Error("nil marked")
	}
}

// A database that accepts the connection and never answers fails the lookup
// at lookupTimeout, marked unreachable, instead of waiting for the kernel.
func TestLookupOnASilentDatabaseTimesOut(t *testing.T) {
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	db, err := stdsql.Open("mysql", "u:p@tcp("+ln.Addr().String()+")/db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	start := time.Now()
	_, err = scanRowByName(db, "SELECT 1")
	if took := time.Since(start); took > lookupTimeout+2*time.Second {
		t.Errorf("took %v, want about %v", took, lookupTimeout)
	}
	if !protocol.IsUnreachable(err) {
		t.Errorf("%v, want unreachable", err)
	}
}
