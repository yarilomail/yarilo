package imap

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

const imapSieveScriptAttr = "imapsieve/script"

// imapSieveScriptName resolves the Sieve script bound to a mailbox for imapsieve
// (RFC 6785): the /shared/imapsieve/script METADATA annotation on the mailbox,
// falling back to the server-wide annotation under INBOX. "" = none bound.
func (s *session) imapSieveScriptName(h *nsHandle, rel string, guid [16]byte) string {
	if s.srv.opts.MetadataDict == nil {
		return ""
	}
	ctx := context.Background()
	ops := s.metadataOps()
	if name, ok := s.lookupScriptAttr(ctx, ops, s.metadataKey(h, rel, guid, mailbox.AttrShared, imapSieveScriptAttr), rel); ok {
		return name
	}
	if inbox, ok := s.inboxGUID(); ok {
		skey := mailbox.ServerAttrKey(mailbox.AttrShared, inbox, imapSieveScriptAttr)
		if name, ok := s.lookupScriptAttr(ctx, ops, skey, rel); ok {
			return name
		}
	}
	return ""
}

// lookupScriptAttr separates the three answers a dict gives: a bound script, no
// script, and a failure -- which is not "no script" and must not read as one.
func (s *session) lookupScriptAttr(ctx context.Context, ops *dict.OpSettings, key, rel string) (string, bool) {
	vals, found, err := s.srv.opts.MetadataDict.Lookup(ctx, ops, key)
	if err != nil {
		// The message stays stored: a dict outage must not refuse mail. It is
		// loud instead, because the script did not run (#1905).
		metricImapSieveLookupErrors.Inc()
		slog.Error("imapsieve: annotation lookup failed; the event runs without a script",
			"user", s.userInfo.Username, "folder", rel, "key", key, "err", err)
		return "", false
	}
	if !found || len(vals) == 0 || len(vals[0]) == 0 {
		return "", false
	}
	return string(vals[0]), true
}

// inboxGUID is the account's INBOX identity, read once: opening the folder on
// every stored message is a reconcile per message (#1902).
func (s *session) inboxGUID() ([16]byte, bool) {
	if s.inboxGUIDOK {
		return s.inboxGUIDVal, true
	}
	// The identity, not a settled folder: a counting open reads the index and
	// leaves the store alone (#1875).
	inbox, err := mailbox.Counting(s.primary.mailbox()).Folder("INBOX", uint32(time.Now().Unix()))
	if err != nil {
		return [16]byte{}, false
	}
	s.inboxGUIDVal, s.inboxGUIDOK = inbox.GUID, true
	return s.inboxGUIDVal, true
}

// runImapSieveEvent runs imapsieve for one just-stored message and applies the
// resulting actions. h/rel/folder identify the mailbox the event occurred
// on; uid/filename/altTier the stored message. srcMailbox is the COPY/MOVE source
// (empty for APPEND).
func (s *session) runImapSieveEvent(cause, mailboxName, rel string, h *nsHandle, folder *mailbox.Folder, uid uint32, filename string, altTier bool, srcMailbox string, changedFlags []string) {
	eng := s.srv.opts.SieveEngine
	if eng == nil || !eng.ImapSieveEnabled() {
		return
	}
	s.runImapSieveScript(s.imapSieveScriptName(h, rel, folder.GUID), cause, mailboxName, rel, h, folder, uid, filename, altTier, srcMailbox, changedFlags)
}

// runImapSieveScript is the event with the bound script already resolved: a
// command that stores many messages resolves it once, not once per message.
func (s *session) runImapSieveScript(scriptName, cause, mailboxName, rel string, h *nsHandle, folder *mailbox.Folder, uid uint32, filename string, altTier bool, srcMailbox string, changedFlags []string) {
	eng := s.srv.opts.SieveEngine
	if eng == nil || !eng.ImapSieveEnabled() {
		return
	}
	// Nothing to run means nothing to read: the message was just written, and
	// re-reading it for a script that does not exist is the hot path (#1902).
	if scriptName == "" && !eng.HasImapGlobals() {
		return
	}

	rc, err := h.box.Fetch(rel, filename, altTier)
	if err != nil {
		s.flagCorruptOnRead(h.mailbox(), folder.ID, rel, filename, uid, err)
		slog.Warn("imapsieve: fetch stored message", "user", s.userInfo.Username, "folder", rel, "err", err)
		return
	}
	// A script never runs on part of a body.
	raw, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		s.flagCorruptOnRead(h.mailbox(), folder.ID, rel, filename, uid, err)
		slog.Warn("imapsieve: fetch stored message", "user", s.userInfo.Username, "folder", rel, "err", err)
		return
	}

	res, err := eng.RunIMAPEvent(context.Background(), sieve.IMAPEventOptions{
		Username:        s.userInfo.Username,
		HomeDir:         s.userInfo.Home,
		Cause:           cause,
		Mailbox:         mailboxName,
		SrcMailbox:      srcMailbox,
		ChangedFlags:    changedFlags,
		MsgRaw:          raw,
		ScriptName:      scriptName,
		IdentityAliases: s.userInfo.IdentityAliases,
	})
	if err != nil {
		slog.Error("imapsieve: run", "user", s.userInfo.Username, "cause", cause, "folder", rel, "err", err)
		return
	}
	if res == nil {
		return
	}
	s.applyImapSieveResult(res, h, rel, folder, uid, filename, raw)
}

// applyImapSieveResult applies imapsieve actions to the stored message. The
// message currently lives in (h, rel) as uid. Per RFC 6785: an implicit/explicit
// keep leaves it in place, fileinto copies it into the named mailbox (and, when
// keep is cancelled, the original is expunged - a move), discard expunges it,
// and imap4flags updates its flags.
func (s *session) applyImapSieveResult(res *sieve.FilterResult, h *nsHandle, rel string, folder *mailbox.Folder, uid uint32, filename string, raw []byte) {
	// discard: the script cancelled keep and filed nowhere.
	if len(res.Deliveries) == 0 {
		s.imapSieveExpunge(h, rel, folder, uid, filename)
		return
	}
	keepInPlace := false
	var keepFlags []string
	for _, d := range res.Deliveries {
		if d.FromKeep {
			keepInPlace = true
			keepFlags = d.Flags
			continue
		}
		if d.Folder == rel {
			// fileinto back into the same mailbox - already there.
			keepInPlace = true
			keepFlags = d.Flags
			continue
		}
		s.imapSieveFileInto(d.Folder, raw, d.Flags, d.Create)
	}
	if !keepInPlace {
		s.imapSieveExpunge(h, rel, folder, uid, filename)
		return
	}
	if len(keepFlags) > 0 {
		if err := h.mailbox().UpdateFlags(folder.ID, uid, mailbox.FlagsUpdate{Flags: keepFlags}); err != nil {
			slog.Warn("imapsieve: update flags", "folder", rel, "uid", uid, "err", err)
		}
	}
}

// imapSieveFileInto stores a copy of raw into the named mailbox.
func (s *session) imapSieveFileInto(name string, raw []byte, flags []string, create bool) {
	// :create runs before the handle is opened, not after. Opening no longer
	// initialises the index for a mailbox that is not there (#1072), so the
	// folder has to exist by the time the handle is taken.
	if create {
		if h, rel, derr := s.dispatch(name); derr == nil {
			_ = s.ops.CreateFolder(h.mailbox(), rel, name) // an existing folder is refused, and kept
		}
	}
	dh, drel, df, err := s.ensureFolderHandle(name)
	if err != nil {
		slog.Warn("imapsieve: fileinto target", "folder", name, "err", err)
		return
	}
	// Sieve setflag/addflag name keywords as freely as system flags, and both
	// the store and the record keep the two apart (#1605).
	sysFlags, kws := mailbox.SplitStoredFlags(flags)
	saved, err := s.ops.Save(dh.mailbox(), drel, df, mailops.SaveRequest{
		Body: bytes.NewReader(raw), Size: int64(len(raw)), Flags: sysFlags, Keywords: kws, QuotaFolder: name,
	})
	if err != nil {
		slog.Warn("imapsieve: fileinto save", "folder", name, "err", err)
		return
	}
	nm, newFilename := saved.Meta, saved.Filename
	// Explicit write confirmation (#625): a sieve fileinto lands a message the same
	// way LMTP/APPEND do, but previously only logged on error - so a message that
	// "vanished" could not be told apart from one that was never written. Mirrors
	// the "imap: append saved" line; no message content, only the write coordinates.
	slog.Debug("imapsieve: fileinto saved",
		"user", s.userInfo.Username,
		"folder", name,
		"uid", nm.UID,
		"file", newFilename,
		"size", nm.Size,
	)
}

// imapSieveExpunge removes the message from its current mailbox.
func (s *session) imapSieveExpunge(h *nsHandle, rel string, folder *mailbox.Folder, uid uint32, filename string) {
	// Read the identity while the record is still there: the retraction names
	// the message, and after the expunge nothing can resolve the uid (#1986).
	_ = h.box.Remove(rel, filename)
	guid, err := expungeOne(h.mailbox(), folder.ID, uid)
	if err != nil {
		slog.Warn("imapsieve: expunge", "folder", rel, "uid", uid, "err", err)
		return
	}
	// Without a size, so the quota total cannot be moved by a delta here and
	// this commit pays for a full count. Deliberate, and not to be unified back
	// into the sized path: what #1548 was about is the frequency of the
	// account-wide sweep, and this path runs per Sieve rule, not per client
	// expunge. Getting a size would mean reading the record back after removing
	// it.
	s.emitMailboxChangeIn(h.mailbox(), folder, locks.EventExpunged, uid, 0, guid)
}

// expungeOne expunges uid as read, and once more when another session moved
// the record between the read and the write; a record already gone is done.
func expungeOne(box mailbox.Box, folderID uint64, uid uint32) ([16]byte, error) {
	var guid [16]byte
	for attempt := 0; attempt < 2; attempt++ {
		tx, err := box.Begin(folderID)
		if err != nil {
			return guid, err
		}
		msgs, err := tx.Messages(mailbox.SeqSet{{From: uid, To: uid}})
		if err != nil || len(msgs) == 0 {
			tx.Rollback()
			return guid, err
		}
		guid = msgs[0].GUID
		tx.Expunge(uid)
		res, err := tx.Commit()
		if err != nil || len(res.Skipped) == 0 {
			return guid, err
		}
	}
	return guid, fmt.Errorf("uid %d kept moving under the expunge", uid)
}
