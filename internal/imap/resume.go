package imap

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	imaplib "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Session resume across backends: snapshots of the client's view on the side
// channel, and a session opened from one (docs-internal#635).

// snapState is a session's snapshot bookkeeping; zero when the login pod did
// not ask for snapshots.
type snapState struct {
	on bool
	// dirty says the view or a field of the snapshot changed since the last
	// one; open that VIEW went out and SNAP has not.
	dirty, open bool
	// seq numbers the snapshots of the session.
	seq uint64
	// enabled is how many extensions were enabled at the last snapshot: ENABLE
	// changes them without the session seeing the command.
	enabled int
	// noSnap is the reason last sent in NOSNAP, so it goes out once.
	noSnap string
	// fetchMsgs says the running FETCH sends LIT before each message.
	fetchMsgs bool
	// cont is the FETCH to continue from a resume, until it runs.
	cont *loginproto.FetchCont
	// selected is the mailbox name the client gave SELECT, as the next backend
	// must open it.
	selected string
	// notify is the NOTIFY SET in force, as the snapshot carries it.
	notify *imaplib.NotifyOptions
}

// errResume is a snapshot this backend cannot resume from; the session ends
// with BYE and the login pod counts it.
type errResume struct{ reason, msg string }

func (e *errResume) Error() string { return e.reason + ": " + e.msg }

func resumeRefused(reason, format string, args ...any) error {
	return &errResume{reason: reason, msg: fmt.Sprintf(format, args...)}
}

// viewChanging is called before untagged data that changes the client's view
// is written, with nothing of a response buffered: the login pod then knows a
// break from here to the next snapshot leaves it a view it cannot describe.
func (s *session) viewChanging() {
	if !s.snap.on {
		return
	}
	s.snap.dirty = true
	if s.snap.open {
		return
	}
	if err := s.mux.Control(loginproto.ControlView); err != nil {
		slog.Debug("imap: view marker not sent", "user", s.username(), "err", err)
		return
	}
	s.snap.open = true
}

// viewChanged marks a change of the snapshot that writes no untagged data
// (ENABLE, SEARCH SAVE, NOTIFY): the next tagged reply sends a snapshot.
func (s *session) viewChanged() { s.snap.dirty = true }

// sendSnapshot sends a snapshot when something changed since the last one.
func (s *session) sendSnapshot() {
	if !s.snap.on {
		return
	}
	if n := len(s.enabledCaps()); n != s.snap.enabled {
		s.snap.enabled, s.snap.dirty = n, true
	}
	if !s.snap.dirty && !s.snap.open {
		return
	}
	s.snap.dirty, s.snap.open = false, false
	st, reason := s.snapshot()
	if reason == "" {
		if b := st.Encode(); len(b) <= s.srv.opts.ResumeStateMaxSize {
			s.snap.noSnap = ""
			s.sendSnapFrames(b)
			return
		}
		reason = loginproto.NoSnapTooLarge
	}
	if reason == s.snap.noSnap {
		return
	}
	s.snap.noSnap = reason
	if err := s.mux.Control(loginproto.ControlNoSnap + " " + reason); err != nil {
		slog.Debug("imap: no-snapshot marker not sent", "user", s.username(), "err", err)
	}
}

// sendSnapFrames writes b as SNAP+ parts and a closing SNAP.
func (s *session) sendSnapFrames(b []byte) {
	enc := base64.StdEncoding.EncodeToString(b)
	part := loginproto.MaxFramePayload - len(loginproto.ControlSnapPart) - 1
	for len(enc) > part {
		if err := s.mux.Control(loginproto.ControlSnapPart + " " + enc[:part]); err != nil {
			slog.Debug("imap: snapshot not sent", "user", s.username(), "err", err)
			return
		}
		enc = enc[part:]
	}
	if err := s.mux.Control(loginproto.ControlSnap + " " + enc); err != nil {
		slog.Debug("imap: snapshot not sent", "user", s.username(), "err", err)
	}
}

// snapshot is the client's view now, or the reason it cannot be resumed.
func (s *session) snapshot() (*loginproto.Snapshot, string) {
	s.snap.seq++
	st := &loginproto.Snapshot{Seq: s.snap.seq}
	for c := range s.enabledCaps() {
		st.Enabled = append(st.Enabled, string(c))
	}
	slices.Sort(st.Enabled)
	if s.snap.notify != nil {
		b, err := json.Marshal(s.snap.notify)
		if err != nil {
			return nil, loginproto.NoSnapTooLarge
		}
		st.Notify = string(b)
	}
	if s.folder == nil {
		return st, ""
	}
	if s.syncModSeq == 0 {
		// A folder without modseqs gives no point to rebuild the view from.
		return nil, loginproto.NoSnapNoModSeq
	}
	st.Selected = s.snap.selected
	st.Examine = s.readOnly
	st.UIDValidity = s.folder.UIDValidity
	// syncModSeq advances only once every change up to it was told, a held
	// expunge included: the low-water mark the snapshot needs.
	st.ViewModSeq = s.syncModSeq
	st.ViewUIDNext = 1
	if n := len(s.knownMsgs); n > 0 {
		st.ViewUIDNext = s.knownMsgs[n-1].uid + 1
	}
	st.ViewCount = uint32(len(s.knownMsgs))
	for kw := range s.knownKeywords {
		st.Keywords = append(st.Keywords, kw)
	}
	slices.Sort(st.Keywords)
	if len(s.savedSearchUIDs) > 0 {
		st.SearchRes = s.savedSearchUIDs.String()
	}
	if len(s.recent) > 0 {
		st.Recent = s.recent.String()
	}
	st.ClaimsRecent = s.claimsRecent
	return st, ""
}

// fetchStarts tells the session a FETCH begins: one that fetches sections,
// which go out as literals, sends LIT before each message, so the login pod
// can continue a reply cut in the middle.
func (s *session) fetchStarts(opts *imaplib.FetchOptions) {
	s.snap.fetchMsgs = s.snap.on && (len(opts.BodySection) > 0 || len(opts.BinarySection) > 0)
	if s.snap.cont != nil {
		// The client holds part of a reply: nothing may reach it before the
		// rest of that reply.
		s.mux.DiscardData(true)
	}
}

// fetchEnds closes a FETCH. A continued one that never reached the message
// whose reply broke leaves the client inside a literal: only closing the
// connection is left.
func (s *session) fetchEnds() {
	if s.snap.cont == nil {
		return
	}
	s.contMissed()
}

// contMissed closes a session whose resumed FETCH did not meet the message
// its reply broke in: the client holds part of a reply nothing can finish.
func (s *session) contMissed() {
	slog.Error("imap: resumed FETCH did not reach the message whose reply broke; closing",
		"user", s.username(), "sid", s.sid, "uid", s.snap.cont.UID)
	s.snap.cont = nil
	s.mux.DiscardData(false)
	_ = s.mux.Close()
}

// fetchMessage is called before a message's FETCH reply is begun. It says
// whether the message is skipped: a FETCH continued from a resume leaves out
// the messages the client already has, and drops the part of the message
// whose reply broke that the client already has.
func (s *session) fetchMessage(uid uint32) (skip bool) {
	if c := s.snap.cont; c != nil {
		if uid < c.UID {
			return true
		}
		if uid > c.UID {
			s.contMissed()
			return true
		}
		s.snap.cont = nil
		s.mux.SkipData(c.Skip)
	}
	if s.snap.fetchMsgs {
		if err := s.mux.Control(fmt.Sprintf("%s %d", loginproto.ControlFetchMsg, uid)); err != nil {
			slog.Debug("imap: fetch marker not sent", "user", s.username(), "err", err)
		}
	}
	return false
}

// notifySet keeps the NOTIFY SET in force for the snapshot.
func (s *session) notifySet(options *imaplib.NotifyOptions) {
	if !s.snap.on {
		return
	}
	s.snap.notify = nil
	if options != nil {
		c := *options
		c.Status = false
		s.snap.notify = &c
	}
	s.viewChanged()
}

// startSnapshots sets up a session whose login pod asked for snapshots: it
// says the backend can resume, then resumes from the preamble's snapshot when
// there is one. A non-nil ResumeState goes into the greeting.
func (s *session) startSnapshots(pc *loginproto.PreambleConn, password bool) (*imapserver.ResumeState, error) {
	if !pc.Snap {
		return nil, nil
	}
	if err := pc.Control(fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion)); err != nil {
		return nil, err
	}
	if password {
		// The login pod keeps no password, so the session cannot be opened
		// again without its client (owner, 2026-12-10).
		s.snap.noSnap = loginproto.NoSnapPassword
		return nil, pc.Control(loginproto.ControlNoSnap + " " + loginproto.NoSnapPassword)
	}
	if len(pc.Resume) == 0 {
		s.snap.on = true
		return nil, nil
	}
	// Off while the session is rebuilt: opening the folder writes nothing to
	// the client, so it must send no VIEW either.
	rs, err := s.resume(pc.Resume, pc.Cont)
	if err == nil && pc.Cont != nil {
		pc.Unread(pc.Cont.Command)
	}
	if err != nil {
		var er *errResume
		if errors.As(err, &er) {
			slog.Info("imap: session not resumed", "user", s.username(), "sid", s.sid, "reason", er.reason, "err", er.msg)
		}
		return nil, &imaplib.Error{Type: imaplib.StatusResponseTypeBye, Code: imaplib.ResponseCodeUnavailable,
			Text: "Session could not be resumed, log in again"}
	}
	s.snap.on = true
	slog.Info("imap: session resumed", "user", s.username(), "sid", s.sid, "folder", s.snap.selected,
		"messages", len(s.knownMsgs), "cont", pc.Cont != nil)
	return rs, nil
}

// resume opens the session from a snapshot. The snapshot is input: it gets no
// more trust than a client command (docs-internal#635 §4.5).
func (s *session) resume(b []byte, cont *loginproto.FetchCont) (*imapserver.ResumeState, error) {
	if len(b) > s.srv.opts.ResumeStateMaxSize {
		return nil, resumeRefused("refused", "snapshot of %d bytes over %d", len(b), s.srv.opts.ResumeStateMaxSize)
	}
	st, err := loginproto.DecodeSnapshot(b)
	if err != nil {
		return nil, resumeRefused("refused", "%v", err)
	}
	rs := &imapserver.ResumeState{Enabled: imaplib.CapSet{}}
	offered := s.srv.caps
	for _, e := range st.Enabled {
		c := imaplib.Cap(e)
		if !offered.Has(c) {
			return nil, resumeRefused("refused", "extension %q not offered here", e)
		}
		rs.Enabled[c] = struct{}{}
	}
	if st.Notify != "" {
		var opts imaplib.NotifyOptions
		dec := json.NewDecoder(strings.NewReader(st.Notify))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&opts); err != nil {
			return nil, resumeRefused("refused", "notify: %v", err)
		}
		opts.Status = false
		if err := s.Notify(nil, &opts); err != nil {
			return nil, resumeRefused("refused", "notify: %v", err)
		}
		s.snap.notify = &opts
	}
	if st.Selected == "" {
		if cont != nil {
			return nil, resumeRefused("refused", "a FETCH to continue with no folder")
		}
		s.snap.enabled = len(rs.Enabled)
		return rs, nil
	}
	if err := s.resumeFolder(st, cont); err != nil {
		return nil, err
	}
	rs.Selected, rs.ReadOnly = true, st.Examine
	s.snap.enabled = len(rs.Enabled)
	return rs, nil
}

// resumeFolder opens the snapshot's folder with the user's rights, as SELECT
// does, and rebuilds the client's numbering in it: the messages it knew that
// are still there, and those expunged since the view's modseq, which go out
// as EXPUNGE at the next point RFC 9051 §7.5.1 allows.
func (s *session) resumeFolder(st *loginproto.Snapshot, cont *loginproto.FetchCont) error {
	if _, err := s.Select(st.Selected, &imaplib.SelectOptions{ReadOnly: st.Examine}); err != nil {
		return resumeRefused("refused", "open %q: %v", st.Selected, err)
	}
	s.snap.selected = st.Selected
	if s.folder.UIDValidity != st.UIDValidity {
		return resumeRefused("uidvalidity", "%d now, %d in the snapshot", s.folder.UIDValidity, st.UIDValidity)
	}
	box := s.folderMailbox()
	current, err := readMessages(box, s.folder.ID)
	if err != nil {
		return resumeRefused("refused", "read %q: %v", st.Selected, err)
	}
	gone, reaches, err := box.Vanished(s.folder.ID, st.ViewModSeq)
	if err != nil {
		return resumeRefused("refused", "expunge history: %v", err)
	}
	if !reaches {
		return resumeRefused("view_gap", "the expunge history does not reach modseq %d", st.ViewModSeq)
	}
	view := make([]sessionMsg, 0, st.ViewCount)
	var held bool
	byUID := make(map[uint32]*mailbox.MessageMeta, len(current))
	for _, m := range current {
		byUID[m.UID] = m
	}
	for _, uid := range gone {
		if uid < st.ViewUIDNext && byUID[uid] == nil {
			view = append(view, sessionMsg{uid: uid})
			held = true
		}
	}
	for _, m := range current {
		if m.UID >= st.ViewUIDNext {
			continue
		}
		// A change after the view's modseq is told again; one before it is
		// known to the client.
		ms := m.ModSeq
		if ms > st.ViewModSeq {
			ms = st.ViewModSeq
		}
		view = append(view, sessionMsg{uid: m.UID, modseq: ms})
	}
	slices.SortFunc(view, func(a, b sessionMsg) int { return int(int64(a.uid) - int64(b.uid)) })
	view = slices.CompactFunc(view, func(a, b sessionMsg) bool { return a.uid == b.uid })
	if uint32(len(view)) != st.ViewCount {
		return resumeRefused("view_gap", "%d messages rebuilt, the client knows %d", len(view), st.ViewCount)
	}
	if cont != nil {
		if err := checkFetchCont(cont, byUID, st.ViewModSeq); err != nil {
			return err
		}
	}
	s.knownMsgs = view
	s.syncModSeq = st.ViewModSeq
	s.hasPendingExpunge = held
	s.knownKeywords = make(map[string]struct{}, len(st.Keywords))
	for _, kw := range st.Keywords {
		s.knownKeywords[kw] = struct{}{}
	}
	inView := func(set imaplib.UIDSet) imaplib.UIDSet {
		var out imaplib.UIDSet
		for _, m := range view {
			if set.Contains(imaplib.UID(m.uid)) {
				out.AddNum(imaplib.UID(m.uid))
			}
		}
		return out
	}
	s.savedSearchUIDs = nil
	if st.SearchRes != "" {
		set, err := parseUIDSet(st.SearchRes)
		if err != nil {
			return resumeRefused("refused", "saved search result: %v", err)
		}
		s.savedSearchUIDs = inView(set)
	}
	s.recent, s.claimsRecent = nil, st.ClaimsRecent
	if st.Recent != "" {
		set, err := parseUIDSet(st.Recent)
		if err != nil {
			return resumeRefused("refused", "recent set: %v", err)
		}
		s.recent = inView(set)
	}
	s.snap.cont = cont
	return nil
}

// checkFetchCont refuses a FETCH that would not be written again byte for
// byte: its message gone or changed since the view, or an item computed
// lazily, whose answer may differ from the first one.
func checkFetchCont(cont *loginproto.FetchCont, byUID map[uint32]*mailbox.MessageMeta, viewModSeq uint64) error {
	m := byUID[cont.UID]
	if m == nil {
		return resumeRefused("refused", "message %d of the broken FETCH is gone", cont.UID)
	}
	if m.ModSeq > viewModSeq {
		return resumeRefused("refused", "message %d changed after the view (modseq %d > %d)", cont.UID, m.ModSeq, viewModSeq)
	}
	if bytes.Contains(bytes.ToUpper(cont.Command), []byte("PREVIEW")) {
		return resumeRefused("refused", "PREVIEW is computed lazily")
	}
	return nil
}

// parseUIDSet reads a UID set as UIDSet.String writes it, with no "*": a
// snapshot names the UIDs it holds.
func parseUIDSet(v string) (imaplib.UIDSet, error) {
	var out imaplib.UIDSet
	for _, part := range strings.Split(v, ",") {
		lo, hi, isRange := strings.Cut(part, ":")
		a, err := strconv.ParseUint(lo, 10, 32)
		if err != nil || a == 0 {
			return nil, fmt.Errorf("imap: uid set %q", part)
		}
		b := a
		if isRange {
			if b, err = strconv.ParseUint(hi, 10, 32); err != nil || b == 0 {
				return nil, fmt.Errorf("imap: uid set %q", part)
			}
		}
		out.AddRange(imaplib.UID(min(a, b)), imaplib.UID(max(a, b)))
	}
	return out, nil
}

// idleRefresh brings IDLE up to the folder: Poll tells new mail as EXISTS and
// another session's expunge as EXPUNGE, never as a smaller count (#3033).
// A session sending snapshots then sends the new view.
func (s *session) idleRefresh(w *imapserver.UpdateWriter, always bool) error {
	if s.knownMsgs == nil {
		return s.refreshIdleCount(w, always)
	}
	if err := s.Poll(w, true); err != nil {
		return err
	}
	if s.snap.on {
		s.sendSnapshot()
	}
	return nil
}

// idleCount is the count the heartbeat tells: the client's view, which a
// heartbeat may not shrink without the EXPUNGE that Poll sends.
func (s *session) idleCount() uint32 {
	if s.knownMsgs != nil {
		return uint32(len(s.knownMsgs))
	}
	return s.folder.Messages
}
