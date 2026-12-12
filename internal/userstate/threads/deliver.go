package threads

import (
	"bytes"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"strings"

	"github.com/yarilomail/yarilo/v2/internal/threading"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Recorder places a delivered message in a conversation and records it.
//
// The sidecar is per account, so the lock is per account: a conversation spans
// folders, and two deliveries into different folders would otherwise assign it
// two thread ids.
type Recorder struct {
	cache *Cache
	// tailSize is the log size past which the pair is merged (§4); 0 never.
	tailSize int64
	// maxThread is how many messages a conversation holds.
	maxThread int
}

// DefaultTailSize is threading.threading_tail_size unset.
const DefaultTailSize = 128 << 10

// RecorderOption configures a Recorder.
type RecorderOption func(*Recorder)

// WithTailSize sets the log size past which the store is merged; 0 never.
func WithTailSize(n int64) RecorderOption { return func(r *Recorder) { r.tailSize = n } }

// WithMaxThread sets how many messages a conversation holds.
func WithMaxThread(n int) RecorderOption { return func(r *Recorder) { r.maxThread = n } }

func NewRecorder(cache *Cache, opts ...RecorderOption) *Recorder {
	if cache == nil {
		cache = NewCache(DefaultIdle)
	}
	r := &Recorder{cache: cache, tailSize: DefaultTailSize, maxThread: DefaultMaxThread}
	for _, o := range append(append([]RecorderOption(nil), cache.limits...), opts...) {
		o(r)
	}
	return r
}

// MergeDue says the log at path has passed the tail size: the caller merges
// it, outside the account's lock (THREADS-STORE.md §4).
func (r *Recorder) MergeDue(path string) bool {
	if r.tailSize <= 0 {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.Size() >= r.tailSize
}

// storeKnown is the pair as threading.Known asks: the first error a lookup
// met is kept for the caller, and answers "unknown" meanwhile.
type storeKnown struct {
	s   *Store
	err error
}

func (k *storeKnown) answer(id string, ok bool, err error) (string, bool) {
	if err != nil && k.err == nil {
		k.err = err
	}
	return id, ok && err == nil
}

func (k *storeKnown) ThreadOfMessage(id string) (string, bool) {
	return k.answer(k.s.ThreadOfMessage(id))
}
func (k *storeKnown) ThreadOfSubject(key string) (string, bool) {
	return k.answer(k.s.ThreadOfSubject(key))
}

func (k *storeKnown) Continuation(id string) string {
	next, err := k.s.Continuation(id)
	if err != nil && k.err == nil {
		k.err = err
	}
	return next
}

func (k *storeKnown) ThreadSize(id string) int {
	n, err := k.s.ThreadSize(id)
	if err != nil && k.err == nil {
		k.err = err
	}
	return n
}

// Record threads one delivered message and returns the thread it belongs to.
//
// guid is the message's identity in this account, and it is also the thread id
// minted when there is nothing to join. Minting from the message rather than
// from randomness is what makes the sidecar REBUILDABLE: the migration step
// walking the same history has to arrive at the same thread ids, and that is
// the property the whole design leans on -- it is why there is no fsync on
// this path.
//
// It also makes the unmigrated account a special case of the same rule rather
// than different behaviour: today every message is its own thread, which is
// exactly threadID == guid.
func (r *Recorder) Record(user, path, guid string, raw []byte) (string, error) {
	id, _, err := r.RecordNew(user, path, guid, raw)
	return id, err
}

// RecordNew is Record that also says whether the sidecar was written.
func (r *Recorder) RecordNew(user, path, guid string, raw []byte) (string, bool, error) {
	if guid == "" {
		return "", false, fmt.Errorf("threads: delivery has no guid")
	}
	// The pair, searched by key: a delivery reads the log's tail and a few
	// pages of the base, not the account (THREADS-STORE.md, #2641).
	store, err := OpenStore(path)
	if err != nil {
		return "", false, err
	}
	defer store.Close() //nolint:errcheck
	// A copy keeps its GUID, and with it the conversation already recorded.
	if id, ok, gerr := store.ThreadOfGUID(guid); gerr != nil {
		return "", false, gerr
	} else if ok {
		return id, false, nil
	}
	known := &storeKnown{s: store}
	p := PlacementFor(known, guid, raw, r.maxThread)
	if known.err != nil {
		return "", false, known.err
	}
	before, _ := os.Stat(path)
	if err := Append(path, store.tail, p); err != nil {
		return "", false, err
	}
	r.cache.Applied(user, path, before, p)
	return p.ThreadID, true, nil
}

// PlacementFor decides where one message belongs, given what the account
// already knows.
//
// Shared by delivery and by the rebuild in yarilo-migrate, and that sharing is
// the point: the rebuild must arrive at the SAME thread ids as the deliveries
// it replays, or it is not a rebuild but a second opinion. Two implementations
// that agree today would drift the first time either is touched.
// Lookups is what a placement asks of an account's conversations.
type Lookups interface {
	threading.Known
	// ThreadSize is how many messages the conversation holds.
	ThreadSize(threadID string) int
	// Continuation is the conversation that continues a full one, or "".
	Continuation(threadID string) string
}

// DefaultMaxThread is threading.threading_max_thread unset.
const DefaultMaxThread = 1000

func PlacementFor(state Lookups, guid string, raw []byte, maxThread int) Placement {
	msg := parseHeaders(raw)
	msg.MessageID = firstOf(msg.MessageID)

	placed := threading.Resolve(threading.Message{
		MessageID:  msg.MessageID,
		InReplyTo:  msg.InReplyTo,
		References: msg.References,
		Subject:    msg.Subject,
	}, state)

	threadID, merged, from := placed.ThreadID, placed.MergedFrom, ""
	// A conversation holds at most maxThread messages, as the reference's
	// conversations do: a full one names its continuation, which a reply
	// follows until one has room; two that together would pass the limit stay
	// apart. Here, not in delivery, so the rebuild places as delivery does.
	if threadID != "" && maxThread > 0 {
		size := state.ThreadSize(threadID)
		if size >= maxThread {
			merged = nil
			// Bounded: a chain corrupted into a cycle must not hang a delivery.
			for hops := 0; size >= maxThread && hops < maxChain; hops++ {
				next := state.Continuation(threadID)
				if next == "" {
					break
				}
				threadID, size = next, state.ThreadSize(next)
			}
			if size >= maxThread {
				threadID, from = "", threadID
			}
		} else if len(merged) > 0 {
			for _, m := range merged {
				size += state.ThreadSize(m)
			}
			if size+1 > maxThread {
				merged = nil
			}
		}
	}
	if threadID == "" {
		// Nothing to join: the conversation is named after this message. See
		// Record for why it is the guid and not something random.
		threadID = guid
	}
	return Placement{
		GUID:          guid,
		MessageID:     msg.MessageID,
		SubjectKey:    placed.SubjectKey,
		ThreadID:      threadID,
		MergedFrom:    merged,
		ContinuesFrom: from,
	}
}

// maxChain caps the continuations one placement follows.
const maxChain = 1 << 16

type headers struct {
	MessageID  string
	InReplyTo  []string
	References []string
	Subject    string
}

// parseHeaders reads the four headers threading needs.
//
// A message whose headers cannot be parsed threads by nothing and becomes its
// own conversation -- which is the honest answer, and the same one it gets
// today. Refusing the delivery over it would be trading mail for metadata.
func parseHeaders(raw []byte) headers {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return headers{}
	}
	return headers{
		MessageID:  strings.TrimSpace(m.Header.Get("Message-ID")),
		InReplyTo:  messageIDs(m.Header.Get("In-Reply-To")),
		References: messageIDs(m.Header.Get("References")),
		Subject:    m.Header.Get("Subject"),
	}
}

// messageIDs splits a header that carries message identifiers.
//
// Split on the brackets rather than on whitespace, because clients emit
// "<a@x>,<b@x>" with no space and whitespace-splitting turns that into one
// token whose middle survives trimming: "a@x>,<b@x", an identifier that
// matches nothing. The error is safe in direction -- a missed join, never a
// wrong one -- but it is a join lost on a shape real clients send.
//
// A header with no brackets at all is still read: some clients omit them, and
// the whitespace split is the right fallback there.
func messageIDs(v string) []string {
	if v == "" {
		return nil
	}
	var out []string
	if strings.Contains(v, "<") {
		rest := v
		for {
			open := strings.Index(rest, "<")
			if open < 0 {
				break
			}
			close := strings.Index(rest[open:], ">")
			if close < 0 {
				break
			}
			if id := strings.TrimSpace(rest[open+1 : open+close]); id != "" {
				out = append(out, id)
			}
			rest = rest[open+close+1:]
		}
		return out
	}
	for _, f := range strings.Fields(v) {
		if id := strings.Trim(f, ","); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// firstOf keeps only the first identifier of a Message-ID header. A header
// carrying two is malformed; taking the first is what every reader does, and
// taking both would let one malformed message join two conversations.
func firstOf(v string) string {
	ids := messageIDs(v)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// PathFor is where an account's threading sidecar lives: beside its other
// per-account control files.
func PathFor(ui *mailbox.UserInfo) string {
	root := mailbox.ControlRoot(ui)
	if root == "" {
		return ""
	}
	return filepath.Join(root, FileName)
}

// Leave takes messages out of their conversations: each in one, an X for
// it, all in one append (#2839). The caller holds the account's thread lock
// and has decided under it that the account keeps no copy of any of them; a
// message in no conversation is skipped. It answers how many left.
func (r *Recorder) Leave(user, path string, guids []string) (int, error) {
	if len(guids) == 0 || path == "" {
		return 0, nil
	}
	store, err := OpenStore(path)
	if err != nil {
		return 0, err
	}
	defer store.Close() //nolint:errcheck
	var out []Leaving
	for _, g := range guids {
		t, ok, gerr := store.ThreadOfGUID(g)
		if gerr != nil {
			return 0, gerr
		}
		if ok {
			out = append(out, Leaving{GUID: g, ThreadID: t})
		}
	}
	if err := Leave(path, store.tail, out); err != nil {
		return 0, err
	}
	// The readers' fold is taken again from the file: the X moved it.
	r.cache.Forget(user)
	return len(out), nil
}
