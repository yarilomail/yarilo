package backendapi

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// messageFlagsRequest adds, removes or replaces flags and keywords on every
// message a query matches.
type messageFlagsRequest struct {
	User      string   `json:"user"`
	Namespace string   `json:"namespace"`
	Op        string   `json:"op"`
	Flags     []string `json:"flags"`
	Query     string   `json:"query"`
}

// systemFlags are the system flags a STORE sets, by their lower-case form.
// \Recent is not one: a session's, never set, so it is refused as any other.
var systemFlags = map[string]string{
	`\answered`: `\Answered`, `\flagged`: `\Flagged`, `\deleted`: `\Deleted`,
	`\seen`: `\Seen`, `\draft`: `\Draft`,
}

// flagsUpdate is the change op names over flags: a word that starts with a
// backslash is a system flag, any other a keyword, as the reference splits
// them. A system flag not in systemFlags (\Recent among them) and a keyword
// that is not an IMAP atom are refused.
func flagsUpdate(op string, flags []string) (mailbox.FlagsUpdate, error) {
	var upd mailbox.FlagsUpdate
	switch op {
	case "add":
		upd.Mode = mailbox.FlagsAdd
	case "remove":
		upd.Mode = mailbox.FlagsRemove
	case "replace":
		upd.Mode = mailbox.FlagsSet
	default:
		return upd, fmt.Errorf("op %q: want add, remove or replace", op)
	}
	if len(flags) == 0 && op != "replace" {
		return upd, fmt.Errorf("flags required for %s", op)
	}
	for _, f := range flags {
		if strings.HasPrefix(f, `\`) {
			sys, ok := systemFlags[strings.ToLower(f)]
			if !ok {
				return upd, fmt.Errorf("invalid system flag %s", f)
			}
			upd.Flags = append(upd.Flags, sys)
			continue
		}
		if !isAtom(f) {
			return upd, fmt.Errorf("invalid keyword %q: not an IMAP atom", f)
		}
		upd.Keywords = append(upd.Keywords, f)
	}
	return upd, nil
}

// isAtom is RFC 3501's atom: one or more characters that are not a control,
// a space or an atom-special.
func isAtom(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r >= 0x7f || strings.ContainsRune(`(){%*"\]`, r) {
			return false
		}
	}
	return true
}

func (s *Server) handleMessageFlags(w http.ResponseWriter, r *http.Request) {
	var req messageFlagsRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	upd, err := flagsUpdate(req.Op, req.Flags)
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	q, err := search.ParseQuery(req.Query, time.Now())
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	uc, ok := s.openForWrite(w, req.User, false)
	if !ok {
		return
	}
	defer uc.Close()
	bundle, ok := readBundle(w, s, uc, req.Namespace)
	if !ok {
		return
	}
	entries, err := bundle.box.ListFolders()
	if err != nil {
		apiError(w, "list folders: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	noWriteDeadline(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc, flush := json.NewEncoder(w), http.NewResponseController(w).Flush
	line := func(v any) {
		if err := enc.Encode(v); err != nil {
			slog.Debug("backendapi: message flags stream", "err", err)
		}
		_ = flush()
	}
	ops := s.writeOps(bundle)
	total := 0
	for _, name := range searchOrder(mailbox.SelectableNames(entries)) {
		if r.Context().Err() != nil {
			break
		}
		total += flagsFolder(r, s, bundle, ops, q, upd, req.User, name, line)
	}
	if total > 0 {
		slog.Info("backendapi: flags changed by a query", "user", req.User, "route", "message/flags",
			"op", req.Op, "flags", strings.Join(req.Flags, " "), "messages", total, "query", req.Query)
	}
}

// flagsFolderFault is a test seam: an error it gives fails the folder as it
// is opened.
var flagsFolderFault = func(string) error { return nil }

// flagsFolder changes one folder's matches in one transaction, as one STORE
// over them, and answers its line; a failure is that folder's line and the
// walk goes on. It answers how many messages changed.
func flagsFolder(r *http.Request, s *Server, b *nsBundle, ops *mailops.Ops, q *search.Query, upd mailbox.FlagsUpdate,
	user, name string, line func(any)) int {
	sep := namespaceSeparator(b)
	if !q.MayMatchIn(name, nil, sep) {
		return 0
	}
	box := b.mbox
	f, err := box.Folder(name, 0)
	if err == nil {
		err = flagsFolderFault(name)
	}
	if err != nil {
		line(map[string]any{"mailbox": name, "error": "open folder: " + err.Error()})
		return 0
	}
	if !q.MayMatchIn(name, &f.GUID, sep) {
		return 0
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		line(map[string]any{"mailbox": name, "error": "read folder: " + err.Error()})
		return 0
	}
	hits, err := matchFolder(r, s, box, q, user, name, f, msgs, sep)
	if r.Context().Err() != nil {
		return 0
	}
	if err != nil {
		line(map[string]any{"mailbox": name, "error": err.Error()})
		return 0
	}
	if len(hits) == 0 {
		return 0
	}
	results, err := ops.SetFlags(box, f, hits, upd)
	if err != nil {
		line(map[string]any{"mailbox": name, "mailbox-guid": fmt.Sprintf("%x", f.GUID[:]), "changed": 0, "error": err.Error()})
		return 0
	}
	line(map[string]any{"mailbox": name, "mailbox-guid": fmt.Sprintf("%x", f.GUID[:]), "changed": len(results)})
	return len(results)
}
