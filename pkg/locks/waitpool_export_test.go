package locks

import "time"

// SetWatchStopDelay widens the window between a wait's answer and the watcher
// letting the connection go, so the order of the two is observable in a row
// rather than argued from the code.
func SetWatchStopDelay(d time.Duration) { watchStopDelay = d }

// AgeWaitPool makes every kept waiting connection look idle for d, so a row
// about the idle timeout does not have to wait it out.
func AgeWaitPool(c *Client, d time.Duration) {
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	for _, slot := range c.waitFree {
		slot.idleSince = slot.idleSince.Add(-d)
	}
}

// SetWaitAnswered runs f after a waiting command's answer is read and before
// the exchange lets go of its context, the window a caller's context can end
// in.
func SetWaitAnswered(f func()) { waitAnswered = f }

// WaitPoolOpen counts the kept waiting slots that hold a connection.
func WaitPoolOpen(c *Client) int {
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	n := 0
	for _, slot := range c.waitFree {
		if slot.conn != nil {
			n++
		}
	}
	return n
}

// CloseWaitPoolConns closes the kept waiting connections and leaves them in
// their slots, as a connection that broke while idle is left.
func CloseWaitPoolConns(c *Client) {
	c.waitMu.Lock()
	defer c.waitMu.Unlock()
	for _, slot := range c.waitFree {
		if slot.conn != nil {
			_ = slot.conn.Close()
		}
	}
}
