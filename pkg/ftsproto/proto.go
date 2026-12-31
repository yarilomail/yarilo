// Package ftsproto is the TAB-delimited, LF-terminated wire protocol between
// session processes and the yarilo-fts service, plus the client. One
// protocol for both modes (embedded and remote), the pkg/locks pattern.
//
//	> VERSION\t1\n                                  - handshake
//	< VERSION\t1\tOK\n
//	> INDEX\t<user>\t<folder>\t<guid>\t<uidvalidity>\t<maxuid>\t<maxrecent>\n
//	> PREPEND\t<user>\t<folder>\t<guid>\t<uidvalidity>\t<maxuid>\n
//	> EXPUNGE\t<user>\t<folder>\t<guid>\t<uidvalidity>\t<uid>\n
//	> LOOKUP\t<user>\t<folder>\t<guid>\t<uidvalidity>\t<query-b64json>\n
//	> STATUS\t<user>\t<folder>\t<guid>\t<uidvalidity>\n
//	> RESCAN\t<user>\t<folder>\t<guid>\t<uidvalidity>\n
//	> DROPFOLDER\t<user>\t<folder>\t<guid>\t<uidvalidity>\n
//	> LOOKUPIN\t<user>\t<request-b64json>\n
//	> COUNTS\t<user>\n
//	> OPTIMIZE\t<user>\n
//	< OK[\t<payload>]\n | NO\t<message>\n | NO\t<code>\t<message>\n
//
// LOOKUP's payload is base64(JSON fts.Result); STATUS's payload is
// "<lastuid>\t<checksum>\t<job state>". Fields never contain TAB/LF (usernames and folder
// names are validated upstream); the query travels base64-encoded.
package ftsproto

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/lineio"
)

const (
	// ProtocolVersion 2: EXPUNGE carries the message GUID, since the index
	// names messages and a copy is not found from (folder, uid) alone (#1986).
	// 3: STATUS carries the folder's job state, so a search waits out a pass
	// that has not had its turn (#3064). 4: STATUS carries the pass's progress,
	// so a pass between two commits is not read as a stall (#3092). 5: STATUS
	// names the job state committing, so a pass's commit is not a stall (#3111).
	ProtocolVersion = "5"
)

// The command verbs, one per Service method plus the handshake.
const (
	CmdVersion  = "VERSION"
	CmdIndex    = "INDEX"
	CmdPrepend  = "PREPEND"
	CmdExpunge  = "EXPUNGE"
	CmdLookup   = "LOOKUP"
	CmdStatus   = "STATUS"
	CmdRescan   = "RESCAN"
	CmdOptimize = "OPTIMIZE"
	// CmdRescanUser rescans the whole user under one hold, not one call and
	// one hold per folder (#1986).
	CmdRescanUser = "RESCANUSER"
	// CmdCounts is the operator counts for one user; a verb of its own, so an
	// old server answers NO rather than a field an old client misreads (#2021).
	CmdCounts = "COUNTS"
	// CmdDropFolder retracts a deleted folder: one index per user means its
	// documents would otherwise keep the terms of a folder that is gone (#2022).
	CmdDropFolder = "DROPFOLDER"
	// CmdLookupIn is one search over a set of folders, answered with every copy
	// inside the set; a verb of its own, so the protocol version stays (#1986).
	CmdLookupIn = "LOOKUPIN"
)

const (
	replyOK = "OK"
	replyNO = "NO"

	// CodeUnavailable rides inside a NO, in a field of its own, rather than as
	// a reply verb of its own.
	//
	// That choice is what makes a mixed rollout safe without ordering: a
	// reader that does not know the code sees a NO whose text happens to start
	// with a word, which is exactly what it did before. IMAP carries
	// [UNAVAILABLE] inside NO for the same reason, so this is the shape we
	// already answer clients with, one floor up (#1409).
	CodeUnavailable = "UNAVAILABLE"
)

// Service is the operation surface both the wire server and the embedded
// client dispatch into. Implemented by internal/ftsservice.
type Service interface {
	// Index queues autoindexing of mbox up to maxUID; an excluded folder is skipped.
	Index(user string, mbox fts.MailboxRef, maxUID uint32, maxRecent int) error
	// Prepend queues mbox up to maxUID ahead of autoindex work: a search is waiting.
	Prepend(user string, mbox fts.MailboxRef, maxUID uint32) error
	// Expunge removes the copy uid of the message guid from mbox.
	Expunge(user string, mbox fts.MailboxRef, uid uint32, guid [16]byte) error
	// Lookup runs q against one folder.
	Lookup(user string, mbox fts.MailboxRef, q fts.Query) (fts.Result, error)
	// Status reports the last indexed UID and the checksum recorded for mbox,
	// and where the service is with its pass.
	Status(user string, mbox fts.MailboxRef) (fts.Status, error)
	// Rescan reconciles the index of mbox with the folder's messages.
	Rescan(user string, mbox fts.MailboxRef) error
	// RescanUser reconciles every folder of user under one hold, returning those done.
	RescanUser(user string) ([]string, error)
	// Counts reports documents, live copies, distinct messages and unrecorded ones.
	Counts(user string) (docs, copies, messages, unrecorded uint64, err error)
	// DropFolder retracts a folder the account no longer has.
	DropFolder(user string, mbox fts.MailboxRef) error
	// LookupIn runs q once over a set of folders.
	LookupIn(user string, folders []fts.MailboxRef, q fts.Query) (fts.SetResult, error)
	// Optimize compacts the index of user.
	Optimize(user string) error
}

// Client is what sessions program against: either Remote (wire) or the
// embedded Service directly.
type Client interface {
	Service
	Close() error
}

// Embedded wraps an in-process Service as a Client (tests / CLI runs).
type Embedded struct{ Service }

// Close implements Client; there is nothing to close.
func (Embedded) Close() error { return nil }

// EncodeQuery carries an fts.Query as one TAB-safe field.
func EncodeQuery(q fts.Query) (string, error) {
	b, err := json.Marshal(q)
	if err != nil {
		return "", fmt.Errorf("ftsproto: encode query: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// DecodeQuery reads a field EncodeQuery wrote.
func DecodeQuery(s string) (fts.Query, error) {
	var q fts.Query
	b, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &q)
	}
	if err != nil {
		return fts.Query{}, fmt.Errorf("ftsproto: decode query: %w", err)
	}
	return q, nil
}

// EncodeResult carries an fts.Result as one TAB-safe field.
func EncodeResult(r fts.Result) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("ftsproto: encode result: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// DecodeResult reads a field EncodeResult wrote.
func DecodeResult(s string) (fts.Result, error) {
	var r fts.Result
	b, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil {
		return fts.Result{}, fmt.Errorf("ftsproto: decode result: %w", err)
	}
	return r, nil
}

// lookupInRequest is LOOKUPIN's one field: the folders and the query travel
// together, base64-encoded, so no folder name or term can break the line.
type lookupInRequest struct {
	Folders []fts.MailboxRef `json:"folders"`
	Query   fts.Query        `json:"query"`
}

func encodeB64JSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("ftsproto: encode: %w", err)
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func decodeB64JSON(s string, v any) error {
	b, err := base64.StdEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil {
		return fmt.Errorf("ftsproto: decode: %w", err)
	}
	return nil
}

// LookupIn implements Service.
func (r *Remote) LookupIn(user string, folders []fts.MailboxRef, q fts.Query) (fts.SetResult, error) {
	req, err := encodeB64JSON(lookupInRequest{Folders: folders, Query: q})
	if err != nil {
		return fts.SetResult{}, err
	}
	payload, err := r.call(CmdLookupIn, user, req)
	if err != nil {
		return fts.SetResult{}, err
	}
	var out fts.SetResult
	return out, decodeB64JSON(payload, &out)
}

// MboxFields flattens a MailboxRef into its wire fields.
func MboxFields(m fts.MailboxRef) []string {
	return []string{m.Name, m.GUID, strconv.FormatUint(uint64(m.UIDValidity), 10)}
}

// ParseMbox reads the three mailbox fields.
func ParseMbox(folder, guid, uidv string) (fts.MailboxRef, error) {
	v, err := strconv.ParseUint(uidv, 10, 32)
	if err != nil {
		return fts.MailboxRef{}, fmt.Errorf("ftsproto: bad uidvalidity %q", uidv)
	}
	return fts.MailboxRef{Name: folder, GUID: guid, UIDValidity: uint32(v)}, nil
}

// Remote is the wire client. Safe for sequential use; a mutex serialises
// request/response pairs on the single connection.
type Remote struct {
	mu   sync.Mutex
	conn net.Conn
	br   *bufio.Reader
}

// Dial connects and performs the VERSION handshake; tlsCfg non-nil is internal mTLS.
func Dial(addr string, tlsCfg *tls.Config, timeout time.Duration) (*Remote, error) {
	var conn net.Conn
	var err error
	if tlsCfg != nil {
		conn, err = (&tls.Dialer{NetDialer: &net.Dialer{Timeout: timeout}, Config: tlsCfg}).DialContext(context.Background(), "tcp", addr)
	} else {
		conn, err = (&net.Dialer{Timeout: timeout}).DialContext(context.Background(), "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("ftsproto: dial: %w: %w", err, ErrUnavailable)
	}
	r := &Remote{conn: conn, br: bufio.NewReader(conn)}
	line, err := r.roundTrip(CmdVersion + "\t" + ProtocolVersion)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if line != CmdVersion+"\t"+ProtocolVersion+"\tOK" {
		conn.Close()
		// The other version during a rollout is an outage, not a refusal (#3088).
		return nil, fmt.Errorf("ftsproto: handshake mismatch: %q: %w", line, ErrUnavailable)
	}
	return r, nil
}

// Close implements Client.
func (r *Remote) Close() error { return r.conn.Close() }

func (r *Remote) roundTrip(req string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.conn.Write([]byte(req + "\n")); err != nil {
		return "", fmt.Errorf("ftsproto: write: %w: %w", err, ErrUnavailable)
	}
	line, err := lineio.ReadLine(r.br, lineio.MaxInternal)
	if err != nil {
		return "", fmt.Errorf("ftsproto: read: %w: %w", err, ErrUnavailable)
	}
	return strings.TrimRight(line, "\n"), nil
}

// call sends a command and maps OK/NO to (payload, error).
func (r *Remote) call(fields ...string) (string, error) {
	line, err := r.roundTrip(strings.Join(fields, "\t"))
	if err != nil {
		return "", err
	}
	verb, rest, _ := strings.Cut(line, "\t")
	switch verb {
	case replyOK:
		return rest, nil
	case replyNO:
		return "", refusalError(rest)
	default:
		return "", fmt.Errorf("ftsproto: unexpected reply %q", line)
	}
}

// ErrUnavailable marks an FTS failure that was the service, or a dependency of
// it, being unreachable, not the service refusing (#2480). Recovered from the wire so the
// classification survives the process boundary: a sentinel wrapped inside
// yarilo-fts does not, which is why an outage used to reach clients as a bare
// NO (#1409).
var ErrUnavailable = errors.New("ftsproto: service unavailable")

// refusalError turns the text after NO into an error, recovering a code when
// one is present.
//
// Tolerant in both directions, deliberately. No code is the older shape and
// keeps its exact behaviour. An unknown code is TEXT, not a parse error: a
// reader that rejected codes it had not been taught would break on the next
// one added, which is the failure this form exists to avoid.
func refusalError(rest string) error {
	if code, text, ok := strings.Cut(rest, "\t"); ok && code == CodeUnavailable {
		return fmt.Errorf("ftsproto: server: %s: %w", text, ErrUnavailable)
	}
	return fmt.Errorf("ftsproto: server: %s", rest)
}

// Index implements Service.
func (r *Remote) Index(user string, m fts.MailboxRef, maxUID uint32, maxRecent int) error {
	f := append([]string{CmdIndex, user}, MboxFields(m)...)
	f = append(f, strconv.FormatUint(uint64(maxUID), 10), strconv.Itoa(maxRecent))
	_, err := r.call(f...)
	return err
}

// Prepend implements Service.
func (r *Remote) Prepend(user string, m fts.MailboxRef, maxUID uint32) error {
	f := append([]string{CmdPrepend, user}, MboxFields(m)...)
	f = append(f, strconv.FormatUint(uint64(maxUID), 10))
	_, err := r.call(f...)
	return err
}

// Expunge implements Service.
func (r *Remote) Expunge(user string, m fts.MailboxRef, uid uint32, guid [16]byte) error {
	f := append([]string{CmdExpunge, user}, MboxFields(m)...)
	f = append(f, strconv.FormatUint(uint64(uid), 10), hex.EncodeToString(guid[:]))
	_, err := r.call(f...)
	return err
}

// Lookup implements Service.
func (r *Remote) Lookup(user string, m fts.MailboxRef, q fts.Query) (fts.Result, error) {
	enc, err := EncodeQuery(q)
	if err != nil {
		return fts.Result{}, err
	}
	f := append([]string{CmdLookup, user}, MboxFields(m)...)
	f = append(f, enc)
	payload, err := r.call(f...)
	if err != nil {
		return fts.Result{}, err
	}
	return DecodeResult(payload)
}

// Status implements Service.
func (r *Remote) Status(user string, m fts.MailboxRef) (fts.Status, error) {
	payload, err := r.call(append([]string{CmdStatus, user}, MboxFields(m)...)...)
	if err != nil {
		return fts.Status{}, err
	}
	f := strings.Split(payload, "\t")
	if len(f) != 4 {
		return fts.Status{}, fmt.Errorf("ftsproto: bad STATUS payload %q", payload)
	}
	l, err1 := strconv.ParseUint(f[0], 10, 32)
	s, err2 := strconv.ParseUint(f[1], 10, 32)
	job := fts.JobState(f[2])
	p, err3 := strconv.ParseUint(f[3], 10, 32)
	switch {
	case err1 != nil || err2 != nil || err3 != nil:
		return fts.Status{}, fmt.Errorf("ftsproto: bad STATUS payload %q", payload)
	case job != fts.JobIdle && job != fts.JobQueued && job != fts.JobDeferred && job != fts.JobRunning && job != fts.JobCommitting:
		return fts.Status{}, fmt.Errorf("ftsproto: STATUS names no job state: %q", payload)
	}
	return fts.Status{LastUID: uint32(l), Checksum: uint32(s), Job: job, Progress: uint32(p)}, nil
}

// Rescan implements Service.
func (r *Remote) Rescan(user string, m fts.MailboxRef) error {
	_, err := r.call(append([]string{CmdRescan, user}, MboxFields(m)...)...)
	return err
}

// RescanUser implements Service.
func (r *Remote) RescanUser(user string) ([]string, error) {
	payload, err := r.call(CmdRescanUser, user)
	if err != nil {
		return nil, err
	}
	if payload == "" {
		return nil, nil
	}
	return strings.Split(payload, "\t"), nil
}

// Counts implements Service.
func (r *Remote) Counts(user string) (uint64, uint64, uint64, uint64, error) {
	payload, err := r.call(CmdCounts, user)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	// Three fields is a server from before the store gap had a number; the
	// fourth is read when it is there (#2031).
	f := strings.Split(payload, "\t")
	if len(f) != 3 && len(f) != 4 {
		return 0, 0, 0, 0, fmt.Errorf("ftsproto: bad COUNTS payload %q", payload)
	}
	var out [4]uint64
	for i, v := range f {
		n, perr := strconv.ParseUint(v, 10, 64)
		if perr != nil {
			return 0, 0, 0, 0, fmt.Errorf("ftsproto: bad COUNTS payload %q", payload)
		}
		out[i] = n
	}
	return out[0], out[1], out[2], out[3], nil
}

// DropFolder implements Service.
func (r *Remote) DropFolder(user string, m fts.MailboxRef) error {
	_, err := r.call(append([]string{CmdDropFolder, user}, MboxFields(m)...)...)
	return err
}

// Optimize implements Service.
func (r *Remote) Optimize(user string) error {
	_, err := r.call(CmdOptimize, user)
	return err
}

// ParseGUID reads a message GUID as the wire spells it: 32 hex characters.
func ParseGUID(s string) ([16]byte, error) {
	var out [16]byte
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != len(out) {
		return out, fmt.Errorf("ftsproto: bad guid %q", s)
	}
	copy(out[:], raw)
	return out, nil
}
