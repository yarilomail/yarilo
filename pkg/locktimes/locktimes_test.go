package locktimes

import (
	"testing"
	"time"
)

// Before any Set a process runs with the defaults; Set replaces them for
// every later Get.
func TestGetIsTheDefaultsUntilSet(t *testing.T) {
	Set(Defaults())
	if Get() != Defaults() {
		t.Fatalf("Get before Set: %+v, want the defaults", Get())
	}
	t.Cleanup(func() { Set(Defaults()) })
	want := Defaults()
	want.MailTTL, want.JMAPWait = 41*time.Second, 3*time.Second
	Set(want)
	if Get() != want {
		t.Errorf("Get after Set: %+v, want %+v", Get(), want)
	}
}

// A hold renews at a third of its lease.
func TestRenewIsAThirdOfTheLease(t *testing.T) {
	for ttl, want := range map[time.Duration]time.Duration{
		30 * time.Second:  10 * time.Second,
		5 * time.Second:   5 * time.Second / 3,
		300 * time.Second: 100 * time.Second,
	} {
		if got := Renew(ttl); got != want {
			t.Errorf("Renew(%v) = %v, want %v", ttl, got, want)
		}
	}
}
