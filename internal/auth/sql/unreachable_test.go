package sql

import (
	"context"
	stdsql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"path/filepath"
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
// at the configured timeout, marked unreachable, instead of waiting for the
// kernel; a different setting gives a different wait.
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
	for _, timeout := range []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond} {
		start := time.Now()
		_, err = scanRowByName(db, timeout, "SELECT 1")
		if took := time.Since(start); took < timeout || took > timeout+500*time.Millisecond {
			t.Errorf("timeout %v: took %v", timeout, took)
		}
		if !protocol.IsUnreachable(err) {
			t.Errorf("timeout %v: %v, want unreachable", timeout, err)
		}
	}
}

// New and NewUserdb refuse a lookup timeout that is not positive.
func TestLookupTimeoutMustBePositive(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		c := Config{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "a.db"), LookupTimeout: d}
		if _, err := New(c); err == nil {
			t.Errorf("New with lookup timeout %v: no error", d)
		}
		if _, err := NewUserdb(c); err == nil {
			t.Errorf("NewUserdb with lookup timeout %v: no error", d)
		}
	}
}

// A row value of any driver type reaches the userdb as text: numbers in
// decimal, booleans as yes/no, NULL as empty.
func TestStringifyRendersEveryColumnType(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want string
	}{
		{nil, ""},
		{[]byte("maildir:~/Maildir"), "maildir:~/Maildir"},
		{"home", "home"},
		{int64(-5), "-5"},
		{int32(1000), "1000"},
		{7, "7"},
		{uint64(18446744073709551615), "18446744073709551615"},
		{true, "yes"},
		{false, "no"},
		{1.5, "1.5"},
		{float64(1e21), "1000000000000000000000"},
		{time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), "2026-12-17 00:00:00 +0000 UTC"},
	} {
		if got := stringify(tc.in); got != tc.want {
			t.Errorf("stringify(%#v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
