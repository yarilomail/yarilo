package ftsservice

import (
	"strings"
	"testing"
)

// The order of passes with one worker. A step is "ask u" (a search), "mail u"
// (a delivery), "pop" or "done" (the one running pass).
func TestPriorityRequestsKeepTheirOrder(t *testing.T) {
	for _, tc := range []struct{ name, steps, want string }{
		{"the first to ask is the first served", "ask a,ask b,ask c", "a b c"},
		{"a second ask keeps the place", "ask a,ask b,ask a,ask b,ask a", "a b"},
		{"an ask goes ahead of deliveries", "mail x,mail y,ask a,ask b", "a b x y"},
		{"a queued delivery that is asked for goes behind the asks", "mail x,ask a,mail y,ask y,ask b", "a y b x"},
		{"a delivery does not take the place of an ask", "ask a,ask b,mail a", "a b"},
		// u30 of surv16: the others ask again during each of their passes (#3104).
		{"an ask during its own pass goes behind those that wait", "ask a,pop,ask b,ask a,ask c,done", "a b c a"},
		{"a delivery during the pass goes to the end", "ask a,pop,mail x,mail a,ask b,done", "a b x a"},
		{"an ask during the pass goes ahead of deliveries", "ask a,pop,mail x,ask a,done", "a a x"},
		{"that ask counts for one pass only", "ask a,pop,ask a,done,pop,mail x,mail a,done", "a a x a"},
		{"a second turn of background work can be asked for again", "ask a,pop,mail x,mail a,done,ask b,ask a", "a b a x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newQueue()
			var got []string
			var running job
			pop := func() {
				if q.depth() == 0 {
					t.Fatal("nothing queued")
				}
				running, _ = q.pop(t.Context())
				got = append(got, running.user)
			}
			for step := range strings.SplitSeq(tc.steps, ",") {
				what, user, _ := strings.Cut(step, " ")
				switch what {
				case "ask":
					q.push(inbox(user), true)
				case "mail":
					q.push(inbox(user), false)
				case "pop":
					pop()
				case "done":
					q.done(running)
				}
			}
			for q.depth() > 0 {
				pop()
				q.done(running)
			}
			if order := strings.Join(got, " "); order != tc.want {
				t.Errorf("served %q, want %q", order, tc.want)
			}
		})
	}
}
