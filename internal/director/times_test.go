package director

import (
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A server is not built with a bound missing: the director has no value of
// its own for any of them, so a missing one is named, not replaced.
func TestANewServerRefusesAMissingTimeBound(t *testing.T) {
	names := reflect.TypeFor[Times]().NumField()
	for i := range names {
		name := reflect.TypeFor[Times]().Field(i).Name
		t.Run(name, func(t *testing.T) {
			o := testOptions(Options{})
			reflect.ValueOf(&o.Times).Elem().Field(i).SetInt(0)
			defer func() {
				r := recover()
				if r == nil || !strings.Contains(r.(error).Error(), name) {
					t.Errorf("Times.%s left at 0: recovered %v, want a refusal naming it", name, r)
				}
			}()
			NewWithOptions(o)
		})
	}
}

// The peer ring fetch gives up at Times.PeerFetchTimeout.
func TestThePeerFetchEndsAtItsTimeout(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer ts.Close()
	defer close(release)
	s := &Server{apiToken: "x", opts: testOptions(Options{Times: Times{PeerFetchTimeout: 100 * time.Millisecond}})}
	start := time.Now()
	if _, err := s.fetchPeerRing(ts.URL[len("http://"):]); err == nil {
		t.Fatal("a peer that never answers gave no error")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the fetch took %v with a 100ms timeout", took)
	}
}

// A ring line to a peer that reads nothing is cut off at
// Times.PeerWriteDeadline.
func TestARingLineEndsAtThePeerWriteDeadline(t *testing.T) {
	srv := NewWithOptions(testOptions(Options{Times: Times{PeerWriteDeadline: 100 * time.Millisecond}}))
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan struct{})
	go func() {
		srv.membership.writeRingLine(a, "BACKEND-SYNC-REQ")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the write to a peer that reads nothing did not end at the 100ms deadline")
	}
}

// A removed backend's tombstone lives Times.BackendTombTTL past the backend
// lease.
func TestTheBackendTombstoneLivesItsKeyPastTheLease(t *testing.T) {
	s := NewWithOptions(testOptions(Options{BackendExpire: 7 * time.Second, Times: Times{BackendTombTTL: 11 * time.Second}}))
	if got, want := s.tombTTL(), 18*time.Second; got != want {
		t.Errorf("tombTTL = %v, want %v", got, want)
	}
}
