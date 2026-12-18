package locks

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes/locktimestest"
)

// deadlineConn records the last deadline set on it.
type deadlineConn struct {
	net.Conn
	deadline time.Time
}

func (c *deadlineConn) SetDeadline(t time.Time) error { c.deadline = t; return nil }
func (c *deadlineConn) Close() error                  { return nil }

// A waiting request's connection stays open for the wait limit plus the
// configured margin, or to the caller's deadline when that comes first.
func TestAWaitKeepsItsConnectionForTheLimitAndTheConfiguredMargin(t *testing.T) {
	locktimestest.With(t, func(lt *locktimes.Times) { lt.WaitDeadlineMargin = 7 * time.Second })
	c := &Client{}
	conn := &deadlineConn{}
	start := time.Now()
	_, stop := c.armWait(context.Background(), &connSlot{conn: conn}, 2*time.Second)
	stop()
	if got := conn.deadline.Sub(start); got < 9*time.Second || got > 10*time.Second {
		t.Errorf("deadline %v after the start, want the 2 s limit plus the 7 s margin", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	want, _ := ctx.Deadline()
	_, stop = c.armWait(ctx, &connSlot{conn: conn}, 2*time.Second)
	stop()
	if !conn.deadline.Equal(want) {
		t.Errorf("deadline %v, want the caller's %v, which comes first", conn.deadline, want)
	}
}
