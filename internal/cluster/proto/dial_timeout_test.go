package proto

import (
	"crypto/tls"
	"errors"
	"strings"
	"testing"
	"time"
)

// Both dials end at the timeout they are given. 192.0.2.1 is a documentation
// address nothing answers on, so without the bound a dial would wait out the
// system's own connect timeout.
func TestADirectorDialEndsAtItsTimeout(t *testing.T) {
	const addr = "192.0.2.1:9102"
	for name, dial := range map[string]func() error{
		"plain": func() error { _, err := Dial(addr, "", 0, 100*time.Millisecond); return err },
		"tls": func() error {
			_, err := DialTLS(addr, "", 0, &tls.Config{MinVersion: tls.VersionTLS12}, 100*time.Millisecond)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			if err := dial(); err == nil {
				t.Fatal("a dial to an address nothing answers on succeeded")
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Errorf("the dial took %v with a 100ms timeout", took)
			}
		})
	}
}

// A dial with no timeout is refused before it dials, naming the key every
// process that dials the director reads.
func TestADirectorDialWithoutATimeoutIsRefused(t *testing.T) {
	for name, dial := range map[string]func() error{
		"plain": func() error { _, err := Dial("192.0.2.1:9102", "", 0, 0); return err },
		"tls": func() error {
			_, err := DialTLS("192.0.2.1:9102", "", 0, &tls.Config{MinVersion: tls.VersionTLS12}, 0)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := dial(); !errors.Is(err, ErrNoDialTimeout) || !strings.Contains(err.Error(), "director_service.peer_dial_timeout") {
				t.Errorf("dial with no timeout: %v, want ErrNoDialTimeout naming the key", err)
			}
		})
	}
}
