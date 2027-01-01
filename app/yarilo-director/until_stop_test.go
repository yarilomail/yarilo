package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// The director reports ready only when told, and a signal or a server error
// ends it also while it still waits for the ring (#3140).
func TestUntilStop(t *testing.T) {
	failed := errors.New("serve failed")
	term := func(s chan<- os.Signal, _ chan<- error) { s <- syscall.SIGTERM }
	fail := func(_ chan<- os.Signal, e chan<- error) { e <- failed }
	for _, tc := range []struct {
		name  string
		ready bool
		stop  func(sig chan<- os.Signal, errs chan<- error)
		sig   os.Signal
		err   error
	}{
		{"a signal after ready", true, term, syscall.SIGTERM, nil},
		{"a signal before ready", false, term, syscall.SIGTERM, nil},
		{"a server error after ready", true, fail, nil, failed},
		{"a server error before ready", false, fail, nil, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready, sigCh, errCh := make(chan struct{}), make(chan os.Signal, 1), make(chan error, 1)
			reports := make(chan bool, 4)
			if !tc.ready {
				tc.stop(sigCh, errCh)
			}
			type end struct {
				sig os.Signal
				err error
			}
			ended := make(chan end, 1)
			go func() {
				sig, err := untilStop(ready, func(v bool) { reports <- v }, sigCh, errCh)
				ended <- end{sig, err}
			}()
			if tc.ready {
				close(ready)
				select {
				case v := <-reports:
					if !v {
						t.Error("reported not ready")
					}
				case <-time.After(10 * time.Second):
					t.Fatal("never reported ready")
				}
				tc.stop(sigCh, errCh)
			}
			select {
			case got := <-ended:
				if got.sig != tc.sig || !errors.Is(got.err, tc.err) {
					t.Errorf("ended with %v, %v; want %v, %v", got.sig, got.err, tc.sig, tc.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("did not end")
			}
			if n := len(reports); n != 0 {
				t.Errorf("%d reports more than asked for", n)
			}
		})
	}
}

// The wait takes the peers and the seconds of the config.
func TestTheJoinReadyWaitComesFromTheConfig(t *testing.T) {
	cfg := config.Defaults()
	cfg.DirectorService.Peers = []string{"ring:9090"}
	cfg.DirectorService.JoinReadyWait = 987
	var peers []string
	var wait time.Duration
	readyAfterJoin(t.Context(), func(_ context.Context, p []string, w time.Duration) <-chan struct{} {
		peers, wait = p, w
		return nil
	}, cfg)
	if !slices.Equal(peers, cfg.DirectorService.Peers) || wait != 987*time.Second {
		t.Errorf("waits for %v as long as %v, want %v and 987s", peers, wait, cfg.DirectorService.Peers)
	}
}
