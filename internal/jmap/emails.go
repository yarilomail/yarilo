package jmap

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/mail"
	"strings"
	"time"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"

	"github.com/yarilomail/yarilo/v2/internal/msgcache"
	"github.com/yarilomail/yarilo/v2/internal/preview"
	"github.com/yarilomail/yarilo/v2/pkg/jmapcore"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// messageRef locates one message: JMAP ids are global to the account, but the
// store addresses a message by folder and UID.
type messageRef struct {
	folder   string
	folderID uint64
	meta     *mailbox.MessageMeta
	// mailboxID is the JMAP id of the folder the message was found in.
	mailboxID string
}

// emailID is the message GUID, which is also its EMAILID in IMAP (RFC 8474).
// One identity across both protocols is the point, so it goes through the same
// formatter IMAP uses: encoding it here as well would make the match a
// coincidence of implementation that a format change would silently break.
func emailID(m *mailbox.MessageMeta) string {
	return mailbox.FormatObjectID(m.GUID)
}

// findMessages resolves ids through the per-user GUID store; a store that says
// nothing sends this back to the walk it replaces (#1711).
func (s *Server) findMessages(h *userHandle, want map[string]bool) (map[string]messageRef, error) {
	metricIDLookup.Inc()
	if want != nil {
		found, ok, err := s.findThroughStore(h, want)
		if err != nil {
			return nil, err
		}
		if ok {
			metricIDLookupSource.WithLabelValues("store").Inc()
			return found, nil
		}
	}
	metricIDLookupSource.WithLabelValues("walk").Inc()
	return s.findByWalk(h, want)
}

// findThroughStore answers from the store or says it cannot: a partial answer
// would report a message as missing because the store is behind.
func (s *Server) findThroughStore(h *userHandle, want map[string]bool) (map[string]messageRef, bool, error) {
	res := h.mbox
	guids := make([][16]byte, 0, len(want))
	byGUID := make(map[[16]byte]string, len(want))
	for id := range want {
		g, err := parseObjectID(id)
		if err != nil {
			return nil, false, nil
		}
		guids = append(guids, g)
		byGUID[g] = id
	}
	copies, err := res.GUIDCopies(guids)
	if errors.Is(err, mailbox.ErrNoGUIDStore) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if len(copies) == 0 {
		return nil, false, nil
	}

	// Grouped by folder: two ids in one mailbox are one open and one read,
	// which is what the cost per request is made of.
	byFolder := make(map[[16]byte][]mailbox.GUIDRecord, 4)
	for _, c := range copies {
		if _, wanted := byGUID[c.GUID]; !wanted {
			continue
		}
		byFolder[c.FolderGUID] = append(byFolder[c.FolderGUID], c)
	}
	found := make(map[string]messageRef, len(want))
	for folderGUID, group := range byFolder {
		name, f, ferr := h.folderByGUID(folderGUID)
		if ferr != nil {
			return nil, false, ferr
		}
		if f == nil {
			return nil, false, nil
		}
		set := make(mailbox.SeqSet, 0, len(group))
		for _, c := range group {
			set = append(set, mailbox.SeqRange{From: c.UID, To: c.UID})
		}
		metas, merr := h.mbox.Messages(f.ID, set)
		if merr != nil {
			return nil, false, merr
		}
		metricIDLookupRecords.Add(float64(len(metas)))
		mboxID := mailboxID(f.GUID)
		for _, m := range metas {
			id := emailID(m)
			if _, wanted := want[id]; !wanted {
				continue
			}
			if _, seen := found[id]; seen {
				continue
			}
			found[id] = messageRef{folder: name, folderID: f.ID, meta: m, mailboxID: mboxID}
		}
	}
	// A store that names fewer copies than the request asked for is behind,
	// and only the walk can say what is there now.
	if len(found) != len(want) {
		return nil, false, nil
	}
	return found, true, nil
}

// folderByGUID finds the folder a copy names, through the process-wide map:
// the folder list carries no GUIDs, so a cold lookup opens folders (#1711).
func (h *userHandle) folderByGUID(guid [16]byte) (string, *mailbox.Folder, error) {
	if name, ok := h.folders.name(guid); ok {
		f, err := h.mbox.Folder(name, 0)
		if err == nil && f.GUID == guid {
			metricIDLookupFolders.Inc()
			return name, f, nil
		}
		// The name no longer wears that identity: a folder deleted and made
		// again keeps the name and changes the GUID.
		h.folders.forget(guid)
	}
	entries, err := h.box.ListFolders()
	if err != nil {
		return "", nil, fmt.Errorf("jmap: list folders: %w", err)
	}
	for _, e := range entries {
		if !e.Selectable {
			continue
		}
		f, ferr := h.mbox.Folder(e.Name, 0)
		if ferr != nil {
			return "", nil, fmt.Errorf("jmap: open folder %q: %w", e.Name, ferr)
		}
		metricIDLookupFolders.Inc()
		h.folders.remember(f.GUID, e.Name)
		if f.GUID == guid {
			return e.Name, f, nil
		}
	}
	return "", nil, nil
}

// findByWalk is the answer before the store: every folder read until the ids
// are all found. It stays for a store that is empty, behind or refused.
func (s *Server) findByWalk(h *userHandle, want map[string]bool) (map[string]messageRef, error) {
	entries, err := h.box.ListFolders()
	if err != nil {
		return nil, fmt.Errorf("jmap: list folders: %w", err)
	}
	found := make(map[string]messageRef, len(want))
	for _, e := range entries {
		if !e.Selectable {
			continue
		}
		f, err := h.mbox.Folder(e.Name, 0)
		if err != nil {
			return nil, fmt.Errorf("jmap: open folder %q: %w", e.Name, err)
		}
		metricIDLookupFolders.Inc()
		// The walk opens every folder anyway: what it learns is what the next
		// lookup would otherwise pay for again.
		h.folders.remember(f.GUID, e.Name)
		metas, err := h.mbox.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
		if err != nil {
			return nil, fmt.Errorf("jmap: read folder %q: %w", e.Name, err)
		}
		metricIDLookupRecords.Add(float64(len(metas)))
		mboxID := mailboxID(f.GUID)
		for _, m := range metas {
			id := emailID(m)
			if want != nil && !want[id] {
				continue
			}
			if _, seen := found[id]; seen {
				continue
			}
			found[id] = messageRef{folder: e.Name, folderID: f.ID, meta: m, mailboxID: mboxID}
		}
		if want != nil && len(found) == len(want) {
			break
		}
	}
	return found, nil
}

// parseObjectID reads the hex form an id is written in.
func parseObjectID(id string) ([16]byte, error) {
	var out [16]byte
	raw, err := hex.DecodeString(id)
	if err != nil || len(raw) != len(out) {
		return out, fmt.Errorf("jmap: %q is no object id", id)
	}
	copy(out[:], raw)
	return out, nil
}

// buildEmail renders one Email. Bodies are read only when a body value or a
// structural property was actually asked for: an Email/get for envelope fields
// must not touch the message at all.
func (s *Server) buildEmail(h *userHandle, ref messageRef, req jmapcore.EmailGetRequest, ceiling uint32, caches *envelopeCaches) (jmapcore.Email, map[string]any, error) {
	var headerFields map[string]any
	m := ref.meta
	// Where it is and what is set on it are the Email's, not one copy's: both
	// read across every mailbox holding the message (RFC 8621 §4).
	copies := h.copiesOf(ref)
	email := jmapcore.Email{
		ID:         emailID(m),
		BlobID:     emailID(m),
		ThreadID:   h.threadOf(emailID(m)),
		MailboxIDs: mailboxIDsOf(copies),
		Keywords:   keywordsAcross(copies),
		Size:       h.mbox.RFC822Size(ref.folder, m),
		ReceivedAt: m.InternalDate.UTC().Format(time.RFC3339),
		BodyValues: map[string]jmapcore.EmailBodyValue{},
	}

	// Nothing below is answerable from the index, so a request that named only
	// index-backed properties never opens the message.
	if !req.NeedsMessage() {
		return email, headerFields, nil
	}

	// A listing asks for subject and sender on every row, which the cached
	// ENVELOPE answers whole -- so the commonest request opens no message at
	// all (#1030). The same file is what IMAP FETCH reads and writes.
	var cache mailbox.EnvelopeCache = (*msgcache.Handle)(nil)
	if req.NeedsHeaders() || req.WantsPreview() {
		cache = caches.folder(ref)
	}
	if req.EnvelopeSuffices() {
		if env := cache.Envelope(m); env != nil {
			fillFromEnvelope(&email, env)
			return email, headerFields, nil
		}
	}

	rc, err := h.mbox.OpenMessage(ref.folder, m)
	if err != nil {
		return email, headerFields, fmt.Errorf("jmap: fetch %s/%d: %w", ref.folder, m.UID, err)
	}
	defer rc.Close() //nolint:errcheck

	// A message that cannot be parsed still exists: Email/query lists it,
	// download serves its bytes and IMAP shows it. Reporting notFound here
	// would leave a client unable to reconcile its own view of the account
	// (#1001), so the object comes back with the half that is trustworthy -
	// everything the index carries - and the header-derived properties stay
	// empty. Malformed headers are ordinary in real mail; this is not an
	// exceptional path.
	//
	// A Fetch failure above is the other condition and keeps its own answer:
	// there the store cannot produce the message at all, download 404s too, and
	// the methods agree that it is absent.
	entity, err := message.Read(rc)
	if err != nil && entity == nil {
		slog.Warn("jmap: message could not be parsed, serving index-derived properties only",
			"folder", ref.folder, "uid", m.UID, "id", email.ID, "err", err)
		return email, headerFields, nil
	}
	fillHeaders(&email, entity.Header)
	// Write back what the parse produced, from the header rather than from the
	// struct: a subject reaches IMAP as the message wrote it (#2008).
	cache.StoreFromHeader(m, entity.Header.Header, msgcache.EnvelopeTextOf(entity.Header.Header))
	// Header field properties are answered from the same parsed block, so a
	// request naming only them costs no more than one naming subject.
	headerFields = headerFieldValues(entity.Header, req.HeaderProperties())

	// A request that named only header properties stops here. Walking the MIME
	// tree is what pulls the message body off disk and decodes it, so for the
	// commonest request a client makes - subject and sender for every row of a
	// mailbox listing - the walk was the entire cost and none of the answer.
	if !req.NeedsStructure() {
		return email, headerFields, nil
	}

	tree := &preview.Part{}
	parts := collectParts(entity, "", tree)
	for _, p := range parts {
		if p.part.PartID != nil {
			id := partBlobID(m, *p.part.PartID)
			p.part.BlobID = &id
		}
		switch {
		case p.disposition == "attachment" || (p.filename != "" && !strings.HasPrefix(p.mediaType, "text/")):
			email.Attachments = append(email.Attachments, p.part)
			email.HasAttachment = true
		case p.mediaType == "text/plain":
			email.TextBody = append(email.TextBody, p.part)
		case p.mediaType == "text/html":
			email.HTMLBody = append(email.HTMLBody, p.part)
		}
	}

	// The preview is made from the bodies the walk above already decoded, so
	// it costs no second read. It is the text IMAP PREVIEW gives for the same
	// message, HTML-only mail included.
	// The cached record is the one IMAP PREVIEW answers from; a miss is made
	// here and written back for both.
	if text, ok := cache.Preview(m); ok {
		email.Preview = text
	} else if len(tree.Children) > 0 {
		email.Preview = preview.Of(tree.Children[0])
		cache.StorePreview(m, email.Preview)
	}

	if req.WantsBodyValues() {
		limit := jmapcore.EffectiveBodyBytes(req.MaxBodyValueBytes, ceiling)
		for _, p := range parts {
			if !wantsPart(req, p.mediaType) || p.part.PartID == nil {
				continue
			}
			value, truncated := jmapcore.TruncateBody(p.body, limit)
			if p.mediaType == "text/html" {
				value, truncated = jmapcore.TruncateHTML(p.body, limit)
			}
			email.BodyValues[*p.part.PartID] = jmapcore.EmailBodyValue{
				Value:             value,
				IsEncodingProblem: p.encodingProblem,
				IsTruncated:       truncated,
			}
		}
	}
	return email, headerFields, nil
}

func wantsPart(req jmapcore.EmailGetRequest, mediaType string) bool {
	switch {
	case req.FetchAllBodyValues:
		return true
	case req.FetchTextBodyValues && mediaType == "text/plain":
		return true
	case req.FetchHTMLBodyValues && mediaType == "text/html":
		return true
	}
	return false
}

// walkedPart is one MIME part plus what building the Email needs from it.
type walkedPart struct {
	part            jmapcore.EmailBodyPart
	mediaType       string
	disposition     string
	filename        string
	body            string
	encodingProblem bool
}

// collectParts flattens the MIME tree, numbering parts as RFC 8621 §4.1.4
// requires: "1", "1.1", "2" and so on.
// collectParts walks the MIME tree. When parent is not nil, each part is also
// added under it as a preview.Part, so the preview can be chosen from the tree
// without a second walk.
func collectParts(e *message.Entity, prefix string, parent *preview.Part) []walkedPart {
	mediaType, params, err := mime.ParseMediaType(e.Header.Get("Content-Type"))
	if err != nil {
		mediaType = "text/plain"
		params = map[string]string{}
	}
	var node *preview.Part
	if parent != nil {
		node = preview.NewPart(e.Header.Get("Content-Type"))
		parent.Children = append(parent.Children, node)
	}
	if mr := e.MultipartReader(); mr != nil {
		var out []walkedPart
		for i := 1; ; i++ {
			sub, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				break
			}
			id := fmt.Sprintf("%d", i)
			if prefix != "" {
				id = prefix + "." + id
			}
			out = append(out, collectParts(sub, id, node)...)
		}
		return out
	}

	partID := prefix
	if partID == "" {
		partID = "1"
	}
	disposition, dispParams, _ := mime.ParseMediaType(e.Header.Get("Content-Disposition"))
	filename := dispParams["filename"]
	if filename == "" {
		filename = params["name"]
	}

	body, readErr := io.ReadAll(e.Body)
	if node != nil && node.IsText() {
		node.Text = body
	}
	p := walkedPart{
		mediaType:       mediaType,
		disposition:     disposition,
		filename:        filename,
		body:            string(body),
		encodingProblem: readErr != nil,
		part: jmapcore.EmailBodyPart{
			PartID: &partID,
			Size:   uint32(len(body)),
			Type:   mediaType,
		},
	}
	if charset := params["charset"]; charset != "" {
		p.part.Charset = &charset
	}
	if filename != "" {
		p.part.Name = &filename
	}
	if disposition != "" {
		p.part.Disposition = &disposition
	}
	if cid := strings.Trim(e.Header.Get("Content-Id"), "<>"); cid != "" {
		p.part.CID = &cid
	}
	return []walkedPart{p}
}

// fillHeaders lifts the envelope fields (RFC 8621 §4.1.2).
func fillHeaders(email *jmapcore.Email, h message.Header) {
	email.Headers = allHeaders(h)
	if s := h.Get("Subject"); s != "" {
		decoded := decodeWord(s)
		email.Subject = &decoded
	}
	if d := h.Get("Date"); d != "" {
		if t, err := mail.ParseDate(d); err == nil {
			s := t.UTC().Format(time.RFC3339)
			email.SentAt = &s
		}
	}
	email.MessageID = messageIDs(h.Get("Message-Id"))
	email.InReplyTo = messageIDs(h.Get("In-Reply-To"))
	email.References = messageIDs(h.Get("References"))
	email.From = addresses(h.Get("From"))
	email.Sender = addresses(h.Get("Sender"))
	email.To = addresses(h.Get("To"))
	email.CC = addresses(h.Get("Cc"))
	email.BCC = addresses(h.Get("Bcc"))
	email.ReplyTo = addresses(h.Get("Reply-To"))
}

// messageIDs splits a header of angle-addr tokens, stripping the brackets: JMAP
// carries the bare ids (§4.1.2.4).
func messageIDs(v string) []string {
	if v == "" {
		return nil
	}
	var out []string
	for _, f := range strings.Fields(v) {
		if id := strings.Trim(f, "<>,"); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func addresses(v string) []jmapcore.EmailAddress {
	if v == "" {
		return nil
	}
	// The parser carries the same decoder as the subject: without it an
	// address list with a windows-1251 name fails to parse at all (#2008).
	parser := mail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader}}
	list, err := parser.ParseList(v)
	if err != nil {
		// An unparseable header is reported as a single address rather than
		// dropped: a client showing the raw value beats showing nothing.
		return []jmapcore.EmailAddress{{Email: v}}
	}
	out := make([]jmapcore.EmailAddress, 0, len(list))
	for _, a := range list {
		addr := jmapcore.EmailAddress{Email: a.Address}
		if a.Name != "" {
			name := a.Name
			addr.Name = &name
		}
		out = append(out, addr)
	}
	return out
}

// decodeWord reads an encoded word with the charsets go-message registers, not
// only the three a bare decoder knows: windows-1251 is ordinary mail here.
func decodeWord(s string) string {
	dec := &mime.WordDecoder{CharsetReader: charset.Reader}
	if out, err := dec.DecodeHeader(s); err == nil {
		return out
	}
	return s
}

func keywordsOf(m *mailbox.MessageMeta) map[string]bool {
	// IMAP system flags map to the JMAP keywords of RFC 8621 §4.1.1.
	systemFlags := map[string]string{
		`\Seen`:     "$seen",
		`\Answered`: "$answered",
		`\Flagged`:  "$flagged",
		`\Draft`:    "$draft",
		`\Deleted`:  "$deleted",
	}
	out := make(map[string]bool, len(m.Flags)+len(m.Keywords))
	for _, f := range m.Flags {
		if kw, ok := systemFlags[f]; ok {
			out[kw] = true
		}
	}
	for _, kw := range m.Keywords {
		out[strings.ToLower(kw)] = true
	}
	return out
}
