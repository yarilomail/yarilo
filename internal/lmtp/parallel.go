package lmtp

import "sync"

// maxParallelDeliveries bounds how many recipients of one transaction are
// delivered at once. lmtp-login sends every recipient a backend owns in one
// transaction; delivered one after another, a message to five would take
// five deliveries' time (#2724). A delivery mostly waits, on the locks
// service and on fsync, rather than computing: twenty at once under a 2-CPU
// limit each took the time of one, with no throttling, so the bound is not
// set by the CPU. It is there because lmtp_max_recipients defaults to no
// limit, and an MTA decides how many recipients a transaction carries
// (#2788).
const maxParallelDeliveries = 32

// deliverAll runs deliver for each recipient, at most maxParallelDeliveries
// at once, and returns when all are done. A recipient named twice is
// delivered twice, one after the other, since both share its UserInfo.
// Replies still go out in RCPT order: the status collector orders them.
func (s *session) deliverAll(rcpts []string, deliver func(rcpt string)) {
	var order []string
	times := map[string]int{}
	for _, r := range rcpts {
		if times[r] == 0 {
			order = append(order, r)
		}
		times[r]++
	}
	if len(order) == 1 {
		for range times[order[0]] {
			deliver(order[0])
		}
		return
	}
	sem := make(chan struct{}, maxParallelDeliveries)
	var wg sync.WaitGroup
	for _, r := range order {
		wg.Add(1)
		sem <- struct{}{}
		go func(r string, n int) {
			defer wg.Done()
			defer func() { <-sem }()
			for range n {
				deliver(r)
			}
		}(r, times[r])
	}
	wg.Wait()
}
