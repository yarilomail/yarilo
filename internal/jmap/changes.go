package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Foo/changes answers "what moved since the state I hold". It is computed by
// diffing the client's description against the account as it is now -- which is
// why the state carries a description rather than a digest (#1216).
//
// Every way of not knowing ends in cannotCalculateChanges, never in a confident
// empty answer: a state from another format version, a state for another object
// type, and a window whose expunge history has been folded away all take the
// same exit. An empty destroyed list means "nothing was deleted", and saying
// that when we cannot see is how a client keeps listing messages that are gone.
func (s *Server) emailChanges(_ context.Context, h *userHandle, accountID string, args json.RawMessage) (any, *jmapcore.MethodError) {
	var req jmapcore.ChangesRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, &jmapcore.MethodError{Type: jmapcore.ErrInvalidArguments, Description: err.Error()}
	}
	if merr := checkAccount(req.AccountID, accountID); merr != nil {
		return nil, merr
	}
	old, merr := parseSince(req.SinceState, jmapcore.KindEmail)
	if merr != nil {
		return nil, merr
	}

	folders, err := s.folderMarks(h)
	if err != nil {
		return nil, storeFailure("Email/changes state failed", accountID, err)
	}
	threadGen, threadPos := h.threadMark()
	newState := folders.description(threadGen, threadPos).String()

	resp := &jmapcore.ChangesResponse{
		AccountID: accountID, OldState: req.SinceState, NewState: newState,
		Created: []string{}, Updated: []string{}, Destroyed: []string{},
	}
	if req.SinceState == newState {
		return resp, nil
	}

	oldByKey := map[[8]byte]jmapcore.StateEntry{}
	for _, e := range old.Entries {
		oldByKey[e.Key] = e
	}
	// goneOld are destroyed ids whose expunged copy the client could have seen.
	goneOld := map[string]bool{}

	// A merge renames the threadId of every message in the swallowed
	// conversation, and touches no folder's markers -- so the diff below
	// cannot see it, and a client syncing Email objects would keep the old
	// conversation for ever. RFC 8620 §5.2 wants those records in updated, and
	// threadId is an Email property (#1425).
	renamed, merr2 := s.threadRenamed(h, old, threadGen, threadPos, accountID)
	if merr2 != nil {
		return nil, merr2
	}
	resp.Updated = append(resp.Updated, renamed...)

	for _, f := range folders {
		prev, known := oldByKey[f.key]
		if !known {
			// A folder the client has never seen: everything in it is new.
			ids, err := s.folderMessageIDs(h, f, 0, 0)
			if err != nil {
				return nil, storeFailure("Email/changes read", accountID, err)
			}
			resp.Created = append(resp.Created, ids.created...)
			continue
		}
		delete(oldByKey, f.key)
		prevUIDValidity, prevModSeq, prevNextUID := fieldsOf(prev)
		if prevUIDValidity != uint64(f.folder.UIDValidity) {
			// The folder was recreated under the same identity: nothing the
			// client holds for it is valid any more.
			return nil, cannotCalculate("a mailbox was recreated; its messages must be refetched")
		}
		if prevModSeq == f.folder.HighestModSeq {
			continue // nothing happened here
		}
		ids, err := s.folderMessageIDs(h, f, prevModSeq, uint32(prevNextUID))
		if err != nil {
			return nil, storeFailure("Email/changes read", accountID, err)
		}
		resp.Created = append(resp.Created, ids.created...)
		resp.Updated = append(resp.Updated, ids.updated...)

		vanished, complete, err := h.mbox.VanishedGUIDs(f.folder.ID, prevModSeq)
		if err != nil {
			return nil, storeFailure("Email/changes vanished", accountID, err)
		}
		if !complete {
			// The history no longer reaches that state, or an expunge in range
			// cannot be named; decided under the lock the read took. One such
			// folder refuses the WHOLE call: a shorter destroyed list with a
			// fresh state tells the client those messages still exist.
			return nil, cannotCalculate("the deletions since that state can no longer all be listed")
		}
		for _, c := range vanished {
			id := mailbox.FormatObjectID(c.GUID)
			resp.Destroyed = append(resp.Destroyed, id)
			if uint64(c.UID) < prevNextUID {
				goneOld[id] = true
			}
		}
	}

	// Folders in the old description and not in the new one are gone. Their
	// messages went with them, and the expunge records went with the folder, so
	// there is nothing left to enumerate: the client is told to refetch rather
	// than handed a destroyed list we cannot build.
	if len(oldByKey) > 0 {
		return nil, cannotCalculate("a mailbox was deleted; its messages cannot be enumerated after the fact")
	}
	resp.Created, resp.Destroyed, resp.Updated = h.settleCopies(folders, old, goneOld, resp.Created, resp.Destroyed, resp.Updated)
	// A record created since the client's state is reported as created and
	// nothing else: RFC 8620 §5.2 is explicit, and a client told an id is both
	// new and changed has to guess which list to believe. The overlap is real
	// here -- a late message that merges two conversations is new to its folder
	// AND a member of the conversation whose thread was renamed.
	resp.Updated = without(resp.Updated, resp.Created, resp.Destroyed)

	if merr := capChanges(req.MaxChanges, len(resp.Created)+len(resp.Updated)+len(resp.Destroyed)); merr != nil {
		return nil, merr
	}
	return resp, nil
}

// mailboxChanges is the same question for mailboxes, where the whole answer is
// in the two descriptions: an entry that appeared is created, one that changed
// its digest is updated, and one that is gone is DESTROYED -- named explicitly,
// because a client that only sees an entry stop appearing never learns the
// mailbox was deleted.
func (s *Server) mailboxChanges(_ context.Context, h *userHandle, accountID string, args json.RawMessage) (any, *jmapcore.MethodError) {
	var req jmapcore.ChangesRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, &jmapcore.MethodError{Type: jmapcore.ErrInvalidArguments, Description: err.Error()}
	}
	if merr := checkAccount(req.AccountID, accountID); merr != nil {
		return nil, merr
	}
	old, merr := parseSince(req.SinceState, jmapcore.KindMailbox)
	if merr != nil {
		return nil, merr
	}
	list, err := s.mailboxList(h)
	if err != nil {
		return nil, storeFailure("Mailbox/changes failed", accountID, err)
	}

	resp := &jmapcore.ChangesResponse{
		AccountID: accountID, OldState: req.SinceState, NewState: mailboxState(list),
		Created: []string{}, Updated: []string{}, Destroyed: []string{},
	}
	oldByKey := map[[8]byte][]uint64{}
	for _, e := range old.Entries {
		if len(e.Fields) > 0 {
			oldByKey[e.Key] = e.Fields
		}
	}
	for _, mb := range list {
		key := mailboxKeyOf(mb.ID)
		fields, known := oldByKey[key]
		delete(oldByKey, key)
		switch {
		case !known:
			resp.Created = append(resp.Created, mb.ID)
		case fields[0] != mailboxDigest(mb):
			resp.Updated = append(resp.Updated, mb.ID)
		}
	}
	// What is left in the old description no longer exists, and has to be said
	// out loud: a client that merely stops seeing an entry never learns the
	// mailbox was deleted, and keeps it in its list for ever.
	for key, fields := range oldByKey {
		id, ok := destroyedMailboxID(key, fields)
		if !ok {
			return nil, cannotCalculate("a mailbox this server cannot name was deleted")
		}
		resp.Destroyed = append(resp.Destroyed, id)
	}
	// A record created since the client's state is reported as created and
	// nothing else: RFC 8620 §5.2 is explicit, and a client told an id is both
	// new and changed has to guess which list to believe. The overlap is real
	// here -- a late message that merges two conversations is new to its folder
	// AND a member of the conversation whose thread was renamed.
	resp.Updated = without(resp.Updated, resp.Created, resp.Destroyed)

	if merr := capChanges(req.MaxChanges, len(resp.Created)+len(resp.Updated)+len(resp.Destroyed)); merr != nil {
		return nil, merr
	}
	return resp, nil
}

// parseSince turns the client's state into a description, or into the one
// answer that is always safe.
func parseSince(state string, kind byte) (jmapcore.Description, *jmapcore.MethodError) {
	if state == "" {
		return jmapcore.Description{}, &jmapcore.MethodError{
			Type: jmapcore.ErrInvalidArguments, Description: "sinceState is required",
		}
	}
	desc, err := jmapcore.ParseDescription(state, kind)
	if err == nil {
		return desc, nil
	}
	// Both failures mean the same thing to a client -- refetch -- and neither
	// may become a diff. ErrStateVersion is the expected one: a state written
	// by another build of this encoding, which we must not try to read.
	switch {
	case errors.Is(err, jmapcore.ErrStateVersion):
		return jmapcore.Description{}, cannotCalculate("that state was written in another format version")
	default:
		return jmapcore.Description{}, cannotCalculate("that state is not one this server issued")
	}
}

// cannotCalculate is the honest refusal: the client refetches, which RFC 8620
// §5.2 provides for exactly this.
func cannotCalculate(why string) *jmapcore.MethodError {
	return &jmapcore.MethodError{Type: jmapcore.ErrCannotCalculateChanges, Description: why}
}

// storeFailure is where a Go error becomes a method error, and therefore the
// only place that can classify it. jmapcore cannot: it must stay free of yarilo
// imports, so a wrapper around the dispatch would only ever see a MethodError
// that has already thrown the cause away.
//
// A dependency being restarted is temporary and the client should retry;
// serverFail says "something went wrong here", which a client treats as final
// and reports to its user (#1339).
func storeFailure(what, accountID string, err error) *jmapcore.MethodError {
	// A body sealed to a key this request cannot open, under user_key:
	// password: a state the user ends by logging in with the password, not a
	// fault (MAILCRYPT §14.4).
	if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
		slog.Debug("jmap: "+what+": message key locked", "account", accountID)
		return &jmapcore.MethodError{
			Type:        jmapcore.ErrServerUnavailable,
			Description: "message key locked: log in with your password",
		}
	}
	// Every dependency reached over the network on these paths answers the
	// same way: being restarted is a wait, not a defect on this server. The
	// lock service sits under every index read, the auth master under every
	// resolution, and the FTS service under every text search (#1402, #1409).
	//
	// Three names is the limit of this shape. If a fourth dependency needs
	// recognising, give them a marker interface instead -- the same trigger
	// recorded in ftsproto's refusal builder.
	if reply, ok := relayRetryLater(err); ok {
		slog.Warn("jmap: "+what+" refused for now", "account", accountID, "err", err)
		return &jmapcore.MethodError{Type: jmapcore.ErrServerUnavailable, Description: reply}
	}
	if errors.Is(err, locks.ErrUnavailable) ||
		errors.Is(err, authclient.ErrUnavailable) ||
		errors.Is(err, ftsproto.ErrUnavailable) {
		slog.Warn("jmap: "+what+" unavailable", "account", accountID, "err", err)
		return &jmapcore.MethodError{
			Type:        jmapcore.ErrServerUnavailable,
			Description: "the mail store is temporarily unavailable, try again",
		}
	}
	slog.Warn("jmap: "+what+" failed", "account", accountID, "err", err)
	return &jmapcore.MethodError{Type: jmapcore.ErrServerFail}
}

// capChanges enforces maxChanges. RFC 8620 §5.2 says a server that cannot
// answer within the limit returns tooManyChanges rather than a truncated list
// with a new state, which would tell the client it had seen everything.
func capChanges(maxChanges *uint, total int) *jmapcore.MethodError {
	if maxChanges == nil || *maxChanges == 0 || total <= int(*maxChanges) {
		return nil
	}
	return &jmapcore.MethodError{
		Type:        jmapcore.ErrTooManyChanges,
		Description: "more changes than maxChanges; ask again with a larger limit or refetch",
	}
}

func fieldsOf(e jmapcore.StateEntry) (uidValidity, modseq, nextUID uint64) {
	if len(e.Fields) > 0 {
		uidValidity = e.Fields[0]
	}
	if len(e.Fields) > 1 {
		modseq = e.Fields[1]
	}
	if len(e.Fields) > 2 {
		nextUID = e.Fields[2]
	}
	return uidValidity, modseq, nextUID
}

// mailboxQueryChanges is the same standing refusal for Mailbox/queryChanges,
// and for the same reason: a client that reached Mailbox/query will reach for
// this next, and an absent method answers unknownMethod, which reads as "this
// server is broken" rather than "run the query again".
func (s *Server) mailboxQueryChanges(_ context.Context, _ *userHandle, accountID string, args json.RawMessage) (any, *jmapcore.MethodError) {
	var req jmapcore.ChangesRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, &jmapcore.MethodError{Type: jmapcore.ErrInvalidArguments, Description: err.Error()}
	}
	if merr := checkAccount(req.AccountID, accountID); merr != nil {
		return nil, merr
	}
	return nil, cannotCalculate("this server does not track query results; run the query again")
}

// emailQueryChanges implements Email/queryChanges (RFC 8620 §5.6) as a standing
// refusal, which is a decision rather than a gap.
//
// A query result depends on its filter and its sort, so saying which ids
// entered or left a window needs the previous result set. This server does not
// keep one -- that is per-client state on a mailbox that several clients and
// two protocols share -- so the honest answer is that changes cannot be
// calculated, which §5.6 provides for and every client handles by running the
// query again.
//
// It is implemented rather than left absent on purpose. An unimplemented method
// answers unknownMethod, which tells a client the server is broken or the
// capability was mis-advertised; cannotCalculateChanges tells it exactly what to
// do next, and costs one query instead of a failed sync.
func (s *Server) emailQueryChanges(_ context.Context, _ *userHandle, accountID string, args json.RawMessage) (any, *jmapcore.MethodError) {
	var req jmapcore.ChangesRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, &jmapcore.MethodError{Type: jmapcore.ErrInvalidArguments, Description: err.Error()}
	}
	if merr := checkAccount(req.AccountID, accountID); merr != nil {
		return nil, merr
	}
	return nil, cannotCalculate("this server does not track query results; run the query again")
}

// threadPosition is the account's position in its threading log, carried in
// the Email state so a merge is visible to a client syncing Email objects.
//
// Zero when threading is off or the sidecar has not been built: an account
// that never moves this component behaves exactly as it did before threading,
// which is the state of every account the migration step has not reached.
func (h *userHandle) threadMark() (generation, position uint64) {
	if h.threads == nil {
		return 0, 0
	}
	path := threads.PathFor(h.info)
	if path == "" {
		return 0, 0
	}
	state, err := h.threads.Get(h.info.Username, path)
	if err != nil {
		return 0, 0
	}
	return state.Generation(), uint64(state.Head())
}

// threadRenamed lists the messages whose threadId changed since the client's
// state, by replaying the merges recorded in the log tail.
//
// The members come from the CURRENT state rather than from the tail alone: a
// message merged long ago and moved again since must still be named once, and
// the surviving conversation is where all of them are now.
func (s *Server) threadRenamed(h *userHandle, old jmapcore.Description, nowGen, now uint64, accountID string) ([]string, *jmapcore.MethodError) {
	if h.threads == nil || len(old.Extra) != 2 {
		return nil, nil
	}
	sinceGen, since := old.Extra[0], old.Extra[1]
	if sinceGen == nowGen && since == now {
		return nil, nil
	}
	if sinceGen != nowGen || since > now {
		// The log is shorter than the client's position: compacted, and the
		// merges that would answer are folded away.
		return nil, cannotCalculate("the threading history was compacted past that state")
	}
	path := threads.PathFor(h.info)
	ch, err := threads.ChangesSince(path, int(since))
	if errors.Is(err, threads.ErrBeforeBase) {
		return nil, cannotCalculate("the threading history was merged past that state")
	}
	if err != nil {
		return nil, storeFailure("Email/changes threads", accountID, err)
	}
	if len(ch.Destroyed) == 0 {
		// New messages moved the position; they are already reported by the
		// folder markers, so nothing to add.
		return nil, nil
	}
	state, gerr := h.threads.Get(h.info.Username, path)
	if gerr != nil {
		return nil, storeFailure("Email/changes threads", accountID, gerr)
	}
	seen := map[string]bool{}
	var out []string
	state.Read(func(v threads.View) {
		for _, dead := range ch.Destroyed {
			for _, id := range v.Members(dead) {
				if !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
		}
	})
	sort.Strings(out)
	return out, nil
}

// without returns ids from list that appear in none of the others, order
// preserved.
func without(list []string, others ...[]string) []string {
	if len(list) == 0 {
		return list
	}
	drop := make(map[string]bool)
	for _, o := range others {
		for _, id := range o {
			drop[id] = true
		}
	}
	out := list[:0]
	for _, id := range list {
		if !drop[id] {
			out = append(out, id)
		}
	}
	return out
}

// settleCopies judges created and destroyed per Email, not per copy: alive now
// and at the client's state is updated, at neither is in no list (RFC 8620 §5.2).
func (h *userHandle) settleCopies(folders folderMarks, old jmapcore.Description, goneOld map[string]bool, created, destroyed, updated []string) ([]string, []string, []string) {
	oldNext := make(map[[8]byte]uint64, len(old.Entries))
	for _, e := range old.Entries {
		_, _, next := fieldsOf(e)
		oldNext[e.Key] = next
	}
	keyOf := make(map[uint64][8]byte, len(folders))
	for _, f := range folders {
		keyOf[f.folder.ID] = f.key
	}
	ids := append(append([]string{}, created...), destroyed...)
	want := make(map[[16]byte]bool, len(ids))
	guids := make([][16]byte, 0, len(ids))
	for _, id := range ids {
		if g, err := parseObjectID(id); err == nil && !want[g] {
			want[g] = true
			guids = append(guids, g)
		}
	}
	// "No copy" counts only from a store marked whole; a created id it does not
	// name means it is behind even so. Any such id sends the call to the walk.
	var copies map[[16]byte][]emailCopy
	ok := false
	records, err := h.mbox.GUIDCopies(guids)
	folderIDs := make([]uint64, 0, len(folders))
	for _, f := range folders {
		folderIDs = append(folderIDs, f.folder.ID)
	}
	complete := err == nil && h.mbox.GUIDStoreComplete(folderIDs)
	if err == nil {
		copies, ok = h.copiesFromRecords(records)
	}
	isCreated := make(map[string]bool, len(created))
	for _, id := range created {
		isCreated[id] = true
	}
	for _, id := range ids {
		if g, perr := parseObjectID(id); ok && perr == nil && len(copies[g]) == 0 && (isCreated[id] || !complete) {
			ok = false
		}
	}
	if !ok && len(guids) > 0 {
		copies = h.copiesByWalkAll(want)
	}

	var outCreated, outDestroyed []string
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		g, _ := parseObjectID(id)
		now, before := len(copies[g]) > 0, goneOld[id]
		for _, c := range copies[g] {
			next, known := oldNext[keyOf[c.folderID]]
			if known && uint64(c.meta.UID) < next {
				before = true
			}
		}
		switch {
		case now && before:
			updated = append(updated, id)
		case now:
			outCreated = append(outCreated, id)
		case before:
			outDestroyed = append(outDestroyed, id)
		}
	}
	return nonNil(outCreated), nonNil(outDestroyed), updated
}
