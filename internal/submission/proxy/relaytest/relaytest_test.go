package relaytest

import (
	"net"
	"strconv"
	"strings"
	"testing"

	goSmtp "github.com/emersion/go-smtp"
)

// The relay queues a message when it keeps the link, and answers nothing for
// one whose link it drops after the final dot.
func TestTheRelayDropsTheLinkAtItsStage(t *testing.T) {
	cases := []struct {
		stage      string
		wantErr    bool
		wantQueued int
	}{
		{None, false, 1},
		{BeforeMail, true, 0},
		{AfterRcpt, true, 0},
		{AfterFinalDot, true, 0},
	}
	for _, c := range cases {
		t.Run("stage "+c.stage, func(t *testing.T) {
			r := Start(t, c.stage)
			cl, err := goSmtp.Dial(net.JoinHostPort(r.Host, strconv.Itoa(r.Port)))
			if err != nil {
				t.Fatal(err)
			}
			defer cl.Close()
			err = cl.SendMail("a@d.test", []string{"b@e.test"}, strings.NewReader("Subject: x\r\n\r\nx\r\n"))
			if (err != nil) != c.wantErr || r.Queued() != c.wantQueued {
				t.Errorf("err %v, queued %d; want err=%v queued=%d", err, r.Queued(), c.wantErr, c.wantQueued)
			}
		})
	}
}
