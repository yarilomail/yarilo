package proto

import (
	"crypto/tls"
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
