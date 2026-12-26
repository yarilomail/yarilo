package backendapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2/imapserver"
	gomessage "github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // text.utf8 reads every charset FTS does
	"github.com/emersion/go-message/textproto"

	"github.com/yarilomail/yarilo/v2/internal/imaptext"
	"github.com/yarilomail/yarilo/v2/internal/mailcrypt"
	"github.com/yarilomail/yarilo/v2/internal/msgcache"
	"github.com/yarilomail/yarilo/v2/internal/pop3"
	"github.com/yarilomail/yarilo/v2/internal/preview"
	"github.com/yarilomail/yarilo/v2/internal/storage/mailboxbase"
	"github.com/yarilomail/yarilo/v2/internal/storage/search"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// messageSearchRequest is a query over a user's folders and the fields to
// answer per match; no fields answers the folder's GUID and the uid.
type messageSearchRequest struct {
	User      string   `json:"user"`
	Namespace string   `json:"namespace"`
	Query     string   `json:"query"`
	Fields    []string `json:"fields"`
}

// The fields a match is answered with. The reference's names, so a script
// written for one reads the other.
var searchFields = map[string]bool{
	"user": true, "mailbox": true, "mailbox-guid": true, "seq": true, "uid": true, "guid": true,
	"flags": true, "modseq": true, "hdr": true, "body": true, "text": true, "text.utf8": true,
	"body.snippet": true, "body.preview": true, "size.physical": true, "size.virtual": true,
	"date.received": true, "date.sent": true, "date.saved": true,
	"date.received.unixtime": true, "date.sent.unixtime": true, "date.saved.unixtime": true,
	"imap.envelope": true, "imap.body": true, "imap.bodystructure": true, "pop3.uidl": true,
}

// refusedFields are the reference's fields this store has nothing behind.
var refusedFields = map[string]string{
	"mime.parts": "it describes the reference's own storage records",
	"refcount":   "it describes the reference's own storage records",
	"storageid":  "it describes the reference's own storage records",
	"pop3.order": "nothing in yarilo records a POP3 order: POP3 lists INBOX in UID order",
}

// contentFields read the message's bytes.
var contentFields = map[string]bool{
	"hdr": true, "body": true, "text": true, "text.utf8": true, "body.snippet": true, "body.preview": true,
	"date.sent": true, "date.sent.unixtime": true, "imap.envelope": true, "imap.body": true, "imap.bodystructure": true,
}

const searchDateLayout = "2006-01-02 15:04:05"

func checkSearchFields(fields []string) error {
	for _, f := range fields {
		if prefixedField(f) {
			if err := checkPrefixedField(f); err != nil {
				return err
			}
			continue
		}
		if why, ok := refusedFields[f]; ok {
			return fmt.Errorf("field %q is not offered: %s", f, why)
		}
		if !searchFields[f] {
			return fmt.Errorf("unknown field %q", f)
		}
	}
	return nil
}

func (s *Server) handleMessageSearch(w http.ResponseWriter, r *http.Request) {
	var req messageSearchRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	q, err := search.ParseQuery(req.Query, time.Now())
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	fields := req.Fields
	if len(fields) == 0 {
		fields = []string{"mailbox-guid", "uid"}
	}
	if err := checkSearchFields(fields); err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}

	uc, err := s.openUserContextSettled(req.User)
	switch {
	case errors.Is(err, errUserNotFound):
		apiError(w, err.Error(), http.StatusNotFound)
		return
	case errors.Is(err, errUserdbUnavailable):
		apiError(w, err.Error(), http.StatusServiceUnavailable)
		return
	case err != nil:
		apiError(w, err.Error(), http.StatusBadRequest)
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

	// An answer as long as the user's mail: it must not be cut by the
	// server's write timeout.
	noWriteDeadline(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	st := &searchStream{
		s: s, req: req, fields: fields, bundle: bundle, q: q,
		enc: json.NewEncoder(w), flush: http.NewResponseController(w).Flush,
	}
	for _, name := range searchOrder(mailbox.SelectableNames(entries)) {
		if r.Context().Err() != nil {
			break
		}
		st.folder(r, name)
	}
	_ = st.flush()
	if st.read > 0 {
		// It hands over the content of somebody's mail, as message/get does,
		// so it leaves the same trace.
		slog.Warn("backendapi: message content read",
			"user", req.User, "route", "message/search", "messages", st.read, "fields", strings.Join(fields, ","))
	}
}

// searchOrder walks INBOX first, then the rest by name.
func searchOrder(names []string) []string {
	sort.Slice(names, func(i, j int) bool {
		if (names[i] == "INBOX") != (names[j] == "INBOX") {
			return names[i] == "INBOX"
		}
		return names[i] < names[j]
	})
	return names
}

type searchStream struct {
	s      *Server
	req    messageSearchRequest
	fields []string
	bundle *nsBundle
	q      *search.Query
	enc    *json.Encoder
	flush  func() error
	// uidls is INBOX's POP3 UIDLs, made once when the field is asked.
	uidls    map[uint32]string
	uidlsErr error
	read     int
}

func (st *searchStream) line(v any) {
	if err := st.enc.Encode(v); err != nil {
		slog.Debug("backendapi: message search stream", "err", err)
	}
}

func (st *searchStream) fail(folder string, uid uint32, err error) {
	line := map[string]any{"error": err.Error(), "mailbox": folder}
	if uid != 0 {
		line["uid"] = uid
	}
	st.line(line)
}

// beforeSearchFolder is a test seam: it runs as each folder's walk starts.
var beforeSearchFolder = func(context.Context, string) {}

// folder walks one folder: a failure is a line and the walk goes on, as the
// reference goes on to the next folder.
func (st *searchStream) folder(r *http.Request, name string) {
	sep := st.separator()
	if !st.q.MayMatchIn(name, nil, sep) {
		return
	}
	beforeSearchFolder(r.Context(), name)
	if r.Context().Err() != nil {
		return
	}
	f, err := st.bundle.mbox.Folder(name, 0)
	if err != nil {
		st.fail(name, 0, fmt.Errorf("open folder: %w", err))
		return
	}
	if !st.q.MayMatchIn(name, &f.GUID, sep) {
		return
	}
	msgs, err := st.bundle.mbox.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		st.fail(name, 0, fmt.Errorf("read folder: %w", err))
		return
	}
	fm := st.s.opts.Search.Matcher(st.q, st.req.User, f, msgs, sep)
	for i, m := range msgs {
		if r.Context().Err() != nil {
			return
		}
		raw := lazyRaw(st.bundle.mbox, name, m)
		saved := func() (time.Time, error) { return mailboxbase.SavedAt(st.bundle.mbox, name, m) }
		ok, err := fm.Match(search.Message{Seq: uint32(i + 1), Meta: m, Raw: raw.get, Saved: saved})
		if errors.Is(err, mailcrypt.ErrUserKeyLocked) {
			mailcrypt.CountLocked("backend_api")
			st.fail(name, 0, errors.New("the user's key is locked: password mode"))
			return
		}
		if err != nil {
			st.fail(name, m.UID, err)
			continue
		}
		if !ok {
			if st.q.OldestOnly {
				break
			}
			continue
		}
		out, err := st.answer(f, name, uint32(i+1), m, raw)
		if err != nil {
			st.fail(name, m.UID, err)
			continue
		}
		st.line(out)
	}
	_ = st.flush()
}

// separator is the namespace's hierarchy separator, which "%" in a MAILBOX
// pattern stops at, as LIST reads the same pattern.
func (st *searchStream) separator() byte { return namespaceSeparator(st.bundle) }

func namespaceSeparator(b *nsBundle) byte {
	if sep := b.spec.Separator; sep != "" {
		return sep[0]
	}
	return 0
}

// rawReader reads a message once, for every key and field that needs it.
type rawReader struct {
	open func() (io.ReadCloser, error)
	raw  []byte
	err  error
	done bool
}

func lazyRaw(box mailbox.Box, folder string, m *mailbox.MessageMeta) *rawReader {
	return &rawReader{open: func() (io.ReadCloser, error) { return box.OpenMessage(folder, m) }}
}

func (rr *rawReader) get() ([]byte, error) {
	if !rr.done {
		rr.done = true
		rc, err := rr.open()
		if err != nil {
			rr.err = err
		} else {
			rr.raw, rr.err = io.ReadAll(rc)
			_ = rc.Close()
		}
	}
	return rr.raw, rr.err
}

func (st *searchStream) answer(f *mailbox.Folder, name string, seq uint32, m *mailbox.MessageMeta, rr *rawReader) (map[string]any, error) {
	out := make(map[string]any, len(st.fields))
	var raw []byte
	for _, field := range st.fields {
		if (contentFields[field] || prefixedField(field)) && raw == nil {
			var err error
			if raw, err = rr.get(); err != nil {
				return nil, err
			}
			st.read++
		}
		v, err := st.field(field, f, name, seq, m, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		out[field] = v
	}
	return out, nil
}

func (st *searchStream) field(field string, f *mailbox.Folder, name string, seq uint32, m *mailbox.MessageMeta, raw []byte) (any, error) {
	switch field {
	case "user":
		return st.req.User, nil
	case "mailbox":
		return name, nil
	case "mailbox-guid":
		return mailbox.FormatObjectID(f.GUID), nil
	case "seq":
		return seq, nil
	case "uid":
		return m.UID, nil
	case "guid":
		return mailbox.FormatObjectID(m.GUID), nil
	case "flags":
		return strings.Join(append(append([]string{}, m.Flags...), m.Keywords...), " "), nil
	case "modseq":
		return m.ModSeq, nil
	case "hdr":
		h, _ := splitHeader(raw)
		return base64.StdEncoding.EncodeToString(h), nil
	case "body":
		_, b := splitHeader(raw)
		return base64.StdEncoding.EncodeToString(b), nil
	case "text":
		return base64.StdEncoding.EncodeToString(raw), nil
	case "text.utf8":
		return textUTF8(raw), nil
	case "body.snippet", "body.preview":
		return preview.Generate(bytes.NewReader(raw))
	case "size.physical":
		return m.Size, nil
	case "size.virtual":
		return m.RFC822Size(), nil
	case "date.received":
		return m.InternalDate.UTC().Format(searchDateLayout), nil
	case "date.received.unixtime":
		return m.InternalDate.Unix(), nil
	case "date.saved", "date.saved.unixtime":
		t, err := mailboxbase.SavedAt(st.bundle.mbox, name, m)
		if err != nil {
			return nil, err
		}
		if field == "date.saved" {
			return t.UTC().Format(searchDateLayout), nil
		}
		return t.Unix(), nil
	case "date.sent", "date.sent.unixtime":
		t, ok := search.SentDate(raw)
		switch {
		case !ok && field == "date.sent":
			return "", nil
		case !ok:
			return int64(0), nil
		case field == "date.sent":
			return t.UTC().Format(searchDateLayout), nil
		}
		return t.Unix(), nil
	case "imap.envelope":
		hdr, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
		if err != nil && hdr.Len() == 0 {
			return nil, err
		}
		return msgcache.EnvelopeTextOf(hdr), nil
	case "imap.body", "imap.bodystructure":
		bs := imaptext.Canonical(imapserver.ExtractBodyStructure(bytes.NewReader(raw)))
		text, ok := imaptext.WriteBodyStructure(bs, field == "imap.bodystructure")
		if !ok {
			return nil, errors.New("the structure cannot be written")
		}
		return text, nil
	case "pop3.uidl":
		return st.pop3UIDL(name, m)
	}
	if prefixedField(field) {
		return prefixedValue(field, raw)
	}
	return nil, fmt.Errorf("unknown field %q", field)
}

// pop3UIDL is what a POP3 session answers to UIDL for the message; POP3 serves
// only INBOX, so a message elsewhere has none.
func (st *searchStream) pop3UIDL(name string, m *mailbox.MessageMeta) (string, error) {
	if name != "INBOX" {
		return "", nil
	}
	if st.uidls == nil && st.uidlsErr == nil {
		st.uidls, st.uidlsErr = pop3.InboxUIDLs(st.bundle.mbox, st.s.opts.POP3UIDL)
	}
	if st.uidlsErr != nil {
		return "", st.uidlsErr
	}
	return st.uidls[m.UID], nil
}

// splitHeader is the header with its blank line, and the body after it.
func splitHeader(raw []byte) (hdr, body []byte) {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\n' {
			continue
		}
		rest := raw[i+1:]
		switch {
		case bytes.HasPrefix(rest, []byte("\r\n")):
			return raw[:i+3], raw[i+3:]
		case bytes.HasPrefix(rest, []byte("\n")):
			return raw[:i+2], raw[i+2:]
		}
	}
	return raw, nil
}

var wordDecoder = &mime.WordDecoder{CharsetReader: gomessage.CharsetReader}

// textUTF8 is the message as text: each header field decoded to UTF-8 on one
// line, and each text part decoded from its transfer encoding and charset.
// Parts that are not text keep their headers only: their bytes are no text.
func textUTF8(raw []byte) string {
	e, err := gomessage.Read(bytes.NewReader(raw))
	if e == nil {
		return ""
	}
	_ = err // an unknown charset still yields the entity, as FTS reads it
	var b strings.Builder
	writeEntityUTF8(&b, e)
	return b.String()
}

func writeEntityUTF8(b *strings.Builder, e *gomessage.Entity) {
	fields := e.Header.Fields()
	for fields.Next() {
		v := strings.Join(strings.Fields(fields.Value()), " ")
		if dec, err := wordDecoder.DecodeHeader(v); err == nil {
			v = dec
		}
		b.WriteString(fields.Key() + ": " + v + "\n")
	}
	b.WriteString("\n")
	if mr := e.MultipartReader(); mr != nil {
		for {
			p, err := mr.NextPart()
			if err != nil {
				return
			}
			writeEntityUTF8(b, p)
		}
	}
	ct, _, _ := e.Header.ContentType()
	if ct != "" && !strings.HasPrefix(strings.ToLower(ct), "text/") {
		return
	}
	body, _ := io.ReadAll(e.Body)
	b.Write(bytes.ToValidUTF8(body, []byte("�")))
	if len(body) > 0 && body[len(body)-1] != '\n' {
		b.WriteString("\n")
	}
}
