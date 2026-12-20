package imap

import (
	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
)

// autoexpunge runs each namespace's expunge rules as the session ends. The
// connection is closed first: the client has its answer and does not wait for
// the work, as the reference disconnects before it starts. Nothing runs while
// the process is shutting down.
func (s *session) autoexpunge() {
	if s.userInfo == nil || s.ops == nil || autoexpunge.Stopping() {
		return
	}
	var runs []autoexpunge.Runner
	for _, h := range s.orderedHandles() {
		rules := autoexpunge.Rules(h.spec.Mailboxes)
		if len(rules) == 0 || h.mailbox() == nil {
			continue
		}
		runs = append(runs, autoexpunge.Runner{
			Box: h.mailbox(), Ops: s.ops, Rules: rules, Batch: s.srv.opts.AutoexpungeBatch, StampSkew: s.srv.opts.AutoexpungeStampSkew,
			Locker: s.srv.opts.Locker, LockOwner: s.owner(s.userInfo.Username),
			LockTTL: locktimes.Get().UserTTL, Trigger: autoexpunge.TriggerIMAP,
		})
	}
	if len(runs) == 0 {
		return
	}
	if s.imapConn != nil {
		_ = s.imapConn.NetConn().Close()
	}
	for i := range runs {
		runs[i].Run(autoexpunge.Context())
	}
}
