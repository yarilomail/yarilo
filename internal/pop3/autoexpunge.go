package pop3

import (
	"github.com/yarilomail/yarilo/v2/internal/storage/autoexpunge"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/locktimes"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// autoexpunge runs the personal namespace's expunge rules once the session
// is over: the connection is closed first, so the client does not wait for
// the work, and the box is opened again, since QUIT gave its own back before
// answering. Nothing runs while the process is shutting down.
func (s *session) autoexpunge() {
	o := s.srv.opts
	if s.userInfo == nil || len(o.Autoexpunge) == 0 || autoexpunge.Stopping() {
		return
	}
	_ = s.conn.Close()
	ui := s.userInfo
	store := mailbox.SelectPersonalBackend(o.Mailbox, o.MailboxByDriver, ui.Driver).OpenUser(ui)
	box := mailboxbase.Open(store, o.Index.OpenUser(ui))
	defer box.Close()
	r := autoexpunge.Runner{
		Box: box, Ops: mailops.New(s.mailopsConfig(), box, ui), Rules: o.Autoexpunge, Batch: o.AutoexpungeBatch, StampSkew: o.AutoexpungeStampSkew,
		Locker: o.Locker, LockOwner: locks.Owner(ui.Username, s.sid),
		LockTTL: locktimes.Get().UserTTL, Trigger: autoexpunge.TriggerPOP3,
	}
	r.Run(autoexpunge.Context())
}
