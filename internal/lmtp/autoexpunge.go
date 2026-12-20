package lmtp

import (
	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// autoexpunge runs the recipient's personal namespace rules after its
// delivery was answered, on a box of its own: the delivery's was given back
// before the answer. A user with no rule costs nothing, and nothing runs
// while the process is shutting down.
func (s *session) autoexpunge(ui *mailbox.UserInfo) {
	if autoexpunge.Stopping() {
		return
	}
	rules := autoexpunge.Rules(s.personalAuto(ui).Mailboxes)
	if len(rules) == 0 {
		return
	}
	store := mailbox.SelectPersonalBackend(s.opts.Mailbox, s.opts.MailboxByDriver, ui.Driver).OpenUser(ui)
	box := mailboxbase.Open(store, s.opts.Index.OpenUser(ui), mailboxbase.SaveOnly())
	defer box.Close()
	r := autoexpunge.Runner{
		Box: box, Ops: mailops.New(s.mailopsConfig(), box, ui), Rules: rules, Batch: s.opts.AutoexpungeBatch, StampSkew: s.opts.AutoexpungeStampSkew,
		Locker: s.opts.Locker, LockOwner: locks.Owner(ui.Username, ui.LockID()),
		LockTTL: locktimes.Get().UserTTL, Trigger: autoexpunge.TriggerLMTP,
	}
	r.Run(autoexpunge.Context())
}
