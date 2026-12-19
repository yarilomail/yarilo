package mailops

import (
	"log/slog"

	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// SetFlags is IMAP STORE over msgs of one folder with one change for all: one
// index transaction, the change notice, then the store told the set each
// message ended with, where it keeps flags outside the index (maildir names).
// A message the transaction no longer found is not in the answer.
func (o *Ops) SetFlags(box mailbox.Box, f *mailbox.Folder, msgs []*mailbox.MessageMeta, upd mailbox.FlagsUpdate) (map[uint32]mailbox.FlagsResult, error) {
	batch := make(map[uint32]mailbox.FlagsUpdate, len(msgs))
	for _, m := range msgs {
		batch[m.UID] = upd
	}
	results, err := o.UpdateFlags(box, f, batch)
	if err != nil {
		return nil, err
	}
	writes := make([]mailbox.FlagWrite, 0, len(results))
	for _, m := range msgs {
		res, ok := results[m.UID]
		if !ok {
			continue
		}
		name, err := box.MessagePath(f.Name, m)
		if err != nil {
			slog.Warn(o.cfg.Protocol+": the record names no file for its flags, so they stay in the index only",
				"folder", f.Name, "uid", m.UID, "err", err)
			continue
		}
		writes = append(writes, mailbox.FlagWrite{UID: m.UID, Filename: name, Flags: res.Flags, Keywords: res.Keywords})
	}
	box.WriteFlags(f, f.Name, writes)
	return results, nil
}
