package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/yarilomail/yarilo/v2/internal/userstate/threads"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// threadGet implements Thread/get (RFC 8621 §3). Threading is not computed yet,
// so every message is its own thread and a thread id is the id of its only
// message - the same model Mailbox's thread counts and Email.threadId already
// report. Answering with that is consistent; answering notFound would make a
// client believe the message has no thread at all.
func (s *Server) threadGet(ctx context.Context, h *userHandle, accountID string, args json.RawMessage) (any, *jmapcore.MethodError) {
	var req jmapcore.GetRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, &jmapcore.MethodError{Type: jmapcore.ErrInvalidArguments, Description: err.Error()}
	}
	resolveGet(ctx, &req)
	if merr := checkAccount(req.AccountID, accountID); merr != nil {
		return nil, merr
	}
	if req.IDs == nil {
		return nil, &jmapcore.MethodError{Type: jmapcore.ErrInvalidArguments,
			Description: "Thread/get requires ids; a null ids would select every thread"}
	}
	if unknown := jmapcore.UnknownProperties(jmapcore.Thread{}, propsOfGet(req)); len(unknown) > 0 {
		return nil, jmapcore.InvalidProperties(unknown)
	}
	want := make(map[string]bool, len(*req.IDs))
	for _, id := range *req.IDs {
		want[id] = true
	}
	found, err := s.findMessages(h, want)
	if err != nil {
		return nil, storeFailure("Thread/get", accountID, err)
	}
	members, err := h.threadMembers(*req.IDs)
	if err != nil {
		return nil, storeFailure("Thread/get", accountID, err)
	}
	h.dropGoneMembers(members)
	state, serr := h.threadState()
	if serr != nil {
		return nil, storeFailure("Thread/get state", accountID, serr)
	}
	props := propsOfGet(req)
	resp := jmapcore.GetResponse[any]{
		AccountID: accountID,
		State:     state,
		List:      []any{},
		NotFound:  []string{},
	}
	for _, id := range *req.IDs {
		ids := members[id]
		if len(ids) == 0 {
			// No sidecar, or none for this id: the account behaves as it did
			// before threading, where a thread is the message it names. A
			// notFound would tell the client the message has no thread at all,
			// which is a different and wrong answer.
			if _, ok := found[id]; !ok {
				resp.NotFound = append(resp.NotFound, id)
				continue
			}
			ids = []string{id}
		}
		resp.List = append(resp.List, jmapcore.Project(
			jmapcore.Thread{ID: id, EmailIDs: ids}, props, nil))
	}
	return resp, nil
}

// threadMembers reads the conversations the requested ids belong to.
//
// One Read for the whole request: a reader that took the state per id could
// answer from two states -- a message's thread read before a merge, its
// members read after -- and hand the client a conversation that never existed.
//
// An account with no sidecar answers nothing here, and the caller falls back
// to the pre-threading shape. That is the state of every account the migration
// step has not reached, by decision (#1425), so it is the common path rather
// than an error.
func (h *userHandle) threadMembers(ids []string) (map[string][]string, error) {
	out := make(map[string][]string, len(ids))
	if h.threads == nil {
		return out, nil
	}
	path := threads.PathFor(h.info)
	if path == "" {
		return out, nil
	}
	state, err := h.threads.Get(h.info.Username, path)
	if err != nil {
		return nil, err
	}
	state.Read(func(v threads.View) {
		for _, id := range ids {
			threadID, ok := v.ThreadOf(id)
			if !ok {
				continue
			}
			out[id] = v.Members(threadID)
		}
	})
	return out, nil
}

// dropGoneMembers takes out of the answer, and out of their conversations,
// the members the account keeps no copy of: an expunge whose X was never
// written, a crash between the two or a thread lock it could not take, is
// recovered here (#2839). The GUID store decides; without one marked whole
// nothing is dropped.
func (h *userHandle) dropGoneMembers(members map[string][]string) {
	if h.ops == nil || len(members) == 0 {
		return
	}
	var guids [][16]byte
	for _, ids := range members {
		for _, id := range ids {
			if g, err := parseObjectID(id); err == nil {
				guids = append(guids, g)
			}
		}
	}
	gone := h.ops.LeaveConversations(h.mbox, guids, true)
	if len(gone) == 0 {
		return
	}
	for thread, ids := range members {
		kept := ids[:0]
		for _, id := range ids {
			if g, err := parseObjectID(id); err == nil && gone[g] {
				continue
			}
			kept = append(kept, id)
		}
		members[thread] = kept
	}
}

// threadLate records found messages their save left out of the sidecar
// (#2420), one ThreadLate per folder. A lock it cannot take ends the attempt
// for this request: those messages keep their own id until the next read.
func (h *userHandle) threadLate(found map[string]messageRef) {
	if h.threads == nil || h.ops == nil || len(found) == 0 {
		return
	}
	path := threads.PathFor(h.info)
	if path == "" {
		return
	}
	state, err := h.threads.Get(h.info.Username, path)
	if err != nil {
		return
	}
	byFolder := map[string][]*mailbox.MessageMeta{}
	state.Read(func(v threads.View) {
		for _, ref := range found {
			if ref.meta == nil || ref.meta.GUID == ([16]byte{}) {
				continue
			}
			if _, ok := v.ThreadOf(emailID(ref.meta)); !ok {
				byFolder[ref.folder] = append(byFolder[ref.folder], ref.meta)
			}
		}
	})
	for _, folder := range slices.Sorted(maps.Keys(byFolder)) {
		if _, err := h.ops.ThreadLate(folder, byFolder[folder]); err != nil {
			return
		}
	}
}

// threadOf reports the conversation one message belongs to, falling back to
// the message's own id.
//
// The fallback is the pre-threading answer and stays correct: an account the
// migration step has not reached has every message in a conversation of its
// own, and saying so is what the server did before this existed. Returning
// nothing instead would strip threadId from a response that requires it.
func (h *userHandle) threadOf(emailID string) string {
	if h.threads == nil {
		return emailID
	}
	path := threads.PathFor(h.info)
	if path == "" {
		return emailID
	}
	state, err := h.threads.Get(h.info.Username, path)
	if err != nil {
		// A sidecar that cannot be read is not a reason to fail a mail read:
		// the conversation is metadata, the message is not.
		return emailID
	}
	if id, ok := state.ThreadOfGUID(emailID); ok {
		return id
	}
	return emailID
}

// threadState is the account's conversation state: a position in the sidecar
// log, versioned like the others.
//
// A position rather than a description of folders, because a conversation is
// not owned by a folder -- and because the log already records what happened,
// so the records between two positions ARE the answer. This is the one object
// type whose changes need no diffing.
func (h *userHandle) threadState() (string, error) {
	if h.threads == nil {
		return threadStateString(0, 0), nil
	}
	path := threads.PathFor(h.info)
	if path == "" {
		return threadStateString(0, 0), nil
	}
	state, err := h.threads.Get(h.info.Username, path)
	if err != nil {
		return "", err
	}
	return threadStateString(state.Generation(), uint64(state.Head())), nil
}

// threadStateString pairs the compaction generation with the position.
//
// The position alone is a number that stays valid across a compaction while
// meaning something else entirely: a client on record 50 of a log that was
// rewritten to 60 records would be handed records 51..60 of a different
// history as "what changed". The generation is what turns that into a refusal
// -- the same protection the format version gives across builds, per account.
func threadStateString(generation, position uint64) string {
	return jmapcore.Description{Kind: jmapcore.KindThread, Extra: []uint64{generation, position}}.String()
}

// threadChanges implements Thread/changes (RFC 8621 §3.2).
//
// A merge is reported as the swallowed conversation DESTROYED and the
// surviving one UPDATED. That is the client's only way to learn that an id it
// holds names nothing any more -- a merge renames the thread of every message
// that was in the swallowed one, and silence would leave the old conversation
// in its list for ever.
func (s *Server) threadChanges(_ context.Context, h *userHandle, accountID string, args json.RawMessage) (any, *jmapcore.MethodError) {
	var req jmapcore.ChangesRequest
	if err := json.Unmarshal(args, &req); err != nil {
		return nil, &jmapcore.MethodError{Type: jmapcore.ErrInvalidArguments, Description: err.Error()}
	}
	if merr := checkAccount(req.AccountID, accountID); merr != nil {
		return nil, merr
	}
	desc, err := jmapcore.ParseDescription(req.SinceState, jmapcore.KindThread)
	if err != nil || len(desc.Extra) != 2 {
		// A state from another format version, or from another object type.
		// The client resyncs rather than being handed a diff of a layout we
		// misread.
		return nil, cannotCalculate("that state was not issued by this server, or predates its format")
	}
	sinceGen, since := desc.Extra[0], int(desc.Extra[1])

	if h.threads == nil {
		// Threading is off: nothing has changed and nothing ever will until it
		// is on. Saying so beats refusing, which would send a client into a
		// resync loop against an account that has no conversations to sync.
		return jmapcore.ChangesResponse{
			AccountID: accountID, OldState: req.SinceState, NewState: req.SinceState,
			Created: []string{}, Updated: []string{}, Destroyed: []string{},
		}, nil
	}
	path := threads.PathFor(h.info)
	ch, cerr := threads.ChangesSince(path, since)
	if errors.Is(cerr, threads.ErrBeforeBase) {
		// The position names records a merge folded into the base.
		return nil, cannotCalculate("the threading history was merged past that state")
	}
	if cerr != nil {
		return nil, storeFailure("Thread/changes", accountID, cerr)
	}
	if ch.Generation != sinceGen || ch.Head < since {
		// Either the log was rewritten since that state -- so the position
		// names records of a history that no longer exists -- or it is shorter
		// than the client's position outright.
		return nil, cannotCalculate("the threading history was compacted past that state")
	}
	newState := threadStateString(ch.Generation, uint64(ch.Head))
	if merr := capChanges(req.MaxChanges, len(ch.Created)+len(ch.Updated)+len(ch.Destroyed)); merr != nil {
		return nil, merr
	}
	return jmapcore.ChangesResponse{
		AccountID: accountID,
		OldState:  req.SinceState,
		NewState:  newState,
		Created:   nonNil(ch.Created),
		Updated:   nonNil(ch.Updated),
		Destroyed: nonNil(ch.Destroyed),
	}, nil
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
