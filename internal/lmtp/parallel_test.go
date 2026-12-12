package lmtp

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The recipients of one transaction are delivered at once: each delivery
// here waits until all of them have started, which one after another never
// happens (#2724).
func TestRecipientsOfOneTransactionAreDeliveredAtOnce(t *testing.T) {
	rcpts := []string{"a@x.test", "b@x.test", "c@x.test", "d@x.test", "e@x.test"}
	var started sync.WaitGroup
	started.Add(len(rcpts))
	all := make(chan struct{})
	go func() { started.Wait(); close(all) }()
	var late atomic.Int32
	done := make(chan struct{})
	go func() {
		(&session{}).deliverAll(rcpts, func(string) {
			started.Done()
			select {
			case <-all:
			case <-time.After(2 * time.Second):
				late.Add(1)
			}
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deliverAll did not return")
	}
	if n := late.Load(); n != 0 {
		t.Errorf("%d deliveries waited for the others in vain: delivered one after another", n)
	}
}

// At most maxParallelDeliveries run at once, and a recipient named twice is
// delivered twice, never both at once.
func TestParallelDeliveriesAreBoundedAndARepeatedRecipientWaits(t *testing.T) {
	var rcpts []string
	for i := range 3 * maxParallelDeliveries {
		rcpts = append(rcpts, string(rune('a'+i%26))+string(rune('a'+i/26))+"@x.test")
	}
	rcpts = append(rcpts, "aa@x.test", "aa@x.test")
	var running, peak atomic.Int32
	var mu sync.Mutex
	inFlight := map[string]bool{}
	count := map[string]int{}
	overlap := false
	(&session{}).deliverAll(rcpts, func(r string) {
		mu.Lock()
		if inFlight[r] {
			overlap = true
		}
		inFlight[r] = true
		count[r]++
		mu.Unlock()
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		running.Add(-1)
		mu.Lock()
		inFlight[r] = false
		mu.Unlock()
	})
	if p := peak.Load(); p > maxParallelDeliveries || p < 2 {
		t.Errorf("peak %d deliveries at once, want 2..%d", p, maxParallelDeliveries)
	}
	if overlap {
		t.Error("a recipient named twice was delivered twice at once")
	}
	if count["aa@x.test"] != 3 {
		t.Errorf("aa@x.test delivered %d times, want 3 (named three times)", count["aa@x.test"])
	}
}
