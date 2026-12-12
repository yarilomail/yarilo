package lmtp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// saveOne is deliverOne; a test makes a save fail through it.
var saveOne = deliverOne

// target is one save of a delivery: the folder it resolved to and the store
// that holds it.
type target struct {
	d     sieve.Delivery
	mbox  mailbox.Box
	rel   string
	close func()
}

// resolveTargets routes each delivery through the recipient's namespaces, so a
// namespace-prefixed target (Sieve fileinto "Public/News") lands in that
// namespace's store, and makes or replaces a folder that does not exist.
func (s *session) resolveTargets(ops *mailops.Ops, userInfo *mailbox.UserInfo, rcptBox mailbox.UserMailbox,
	rcptMbox mailbox.Box, rcpt, folder string, deliveries []sieve.Delivery) []target {
	out := make([]target, 0, len(deliveries))
	for _, d := range deliveries {
		_, tMbox, rel, closeTarget := s.deliveryTarget(userInfo, rcptBox, rcptMbox, d.Folder, true)
		if d.Create {
			if err := ops.CreateFolder(tMbox, rel, d.Folder); err != nil {
				slog.Warn("lmtp: create folder", "folder", d.Folder, "err", err)
			}
		} else if rel != "INBOX" {
			// The Box makes a configured mailbox here; any other missing
			// folder is the two lda_mailbox knobs' to make, or INBOX's.
			if exists, _ := tMbox.FolderExists(rel); !exists {
				if s.opts.Config.LDAMailboxAutocreate {
					s.ldaCreate(userInfo, tMbox, d.Folder, rel)
				} else {
					fallback := s.defaultMailbox(rcptMbox, folder, d.Folder)
					slog.Info("lmtp: target folder does not exist, delivering to the default mailbox",
						"rcpt", rcpt, "folder", d.Folder, "default", fallback)
					closeTarget()
					tMbox, rel, closeTarget = rcptMbox, fallback, func() {}
				}
			}
		}
		out = append(out, target{d: d, mbox: tMbox, rel: rel, close: closeTarget})
	}
	return out
}

// saveAll saves msg to every target or to none. Each target in the
// recipient's own store (own) is checked against its folder's quota with the
// earlier ones of this delivery counted, before anything is written; a target
// in another namespace's store is not the recipient's to count. A write that
// fails after that removes the copies already written. It closes the targets.
func (s *session) saveAll(ops *mailops.Ops, own mailbox.Box, targets []target, msg []byte, username string) error {
	defer func() {
		for _, t := range targets {
			t.close()
		}
	}()
	size := int64(len(msg))
	defer ops.Quota.ClearPending()
	for _, t := range targets {
		if t.mbox != own {
			continue
		}
		if err := ops.Quota.CheckPlanned(t.rel, size); err != nil {
			return err
		}
	}

	type written struct {
		mbox   mailbox.Box
		rel    string
		folder mailbox.Folder
		uid    uint32
	}
	var done []written
	for _, t := range targets {
		uid, f, _, err := saveOne(ops, t.mbox, t.rel, bytes.NewReader(msg), size, username, s.from, t.d.Flags)
		if err == nil {
			done = append(done, written{t.mbox, t.rel, f, uid})
			continue
		}
		for _, w := range done {
			if rerr := removeSaved(ops, w.mbox, w.folder, w.rel, w.uid); rerr != nil {
				// The copy stays: a retry of the delivery will add a second one.
				slog.Error("lmtp: a saved copy could not be removed after a failed save",
					"folder", w.rel, "uid", w.uid, "err", rerr)
			}
		}
		return err
	}
	ops.Quota.CommitPlanned()
	return nil
}

// removeSaved removes the message just saved as uid in folder.
func removeSaved(ops *mailops.Ops, box mailbox.Box, f mailbox.Folder, rel string, uid uint32) error {
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: uid, To: uid}})
	if err != nil {
		return err
	}
	if len(msgs) != 1 {
		return fmt.Errorf("uid %d not found", uid)
	}
	removed, _, err := ops.ExpungeMarked(box, &f, rel, msgs)
	if err == nil && len(removed) != 1 {
		err = errors.New("not removed")
	}
	return err
}

// keepFlags are the flags the script gave its own keep of the default folder,
// for the save that replaces the script's.
func keepFlags(deliveries []sieve.Delivery, folder string) []string {
	for _, d := range deliveries {
		if d.FromKeep && d.Folder == folder {
			return d.Flags
		}
	}
	return nil
}

// dispatchSieve runs the script's outward actions once its saves are written:
// the redirects and pipes, then, with the delivery accepted, the vacation
// replies, notifications and reports. A redirect or pipe without :copy that
// did not go out brings the message to the default folder when the script
// stored it nowhere; when that is refused and nothing went out, the delivery
// is refused and nothing is sent.
func (s *session) dispatchSieve(ctx context.Context, ops *mailops.Ops, rcptMbox mailbox.Box, fopts sieve.FilterOptions,
	r *sieve.FilterResult, rcpt, folder string, msg []byte, username string, storedNowhere bool) error {
	taken := s.opts.SieveEngine.SendTaken(ctx, fopts, r)
	if taken.KeepBack && storedNowhere {
		slog.Info("lmtp: a redirect of the sieve script did not go out, delivering to the default mailbox", "rcpt", rcpt)
		keep := []target{{d: sieve.Delivery{Folder: folder}, mbox: rcptMbox,
			rel: s.defaultMailbox(rcptMbox, folder, ""), close: func() {}}}
		if err := s.saveAll(ops, rcptMbox, keep, msg, username); err != nil {
			if !taken.Sent {
				return err
			}
			// The message went out elsewhere: the delivery stands.
			slog.Warn("lmtp: the default mailbox refused the kept copy; the message went out elsewhere",
				"rcpt", rcpt, "err", err)
		}
	} else if storedNowhere && !taken.Sent && !taken.KeepBack {
		slog.Info("lmtp: sieve discard", "rcpt", rcpt)
	}
	s.opts.SieveEngine.SendNotices(ctx, fopts, r)
	return nil
}
