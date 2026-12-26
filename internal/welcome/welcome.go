// Package welcome puts the welcome message into a user's INBOX once, on an
// admin call. Whom it welcomed is kept in the METADATA dict under yarilo's
// internal prefix, which no client can name.
package welcome

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Entry is the user's welcome record in the METADATA dict: "pending <time>"
// while the message is being added, "welcomed <time>" once it is.
const Entry = "priv/vendor/yarilo/pvt/welcome"

const (
	statePending  = "pending"
	stateWelcomed = "welcomed"
)

// Default names the text of every domain that has none of its own.
const Default = "default"

var (
	// ErrNoText is a name with no text.
	ErrNoText = errors.New("no welcome text")
	// ErrBadName is a name that is neither default nor a domain.
	ErrBadName = errors.New("a welcome text is named default or by a domain: letters, digits, '.' and '-'")
	// ErrWelcomed is a user the entry says was welcomed already.
	ErrWelcomed = errors.New("already welcomed")
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// Texts reads the welcome texts from the files the path names, at every call,
// so a changed file counts from the next one.
type Texts struct {
	path string
}

// New checks that the default text is there and parses; nil when path is empty.
func New(path string) (*Texts, error) {
	if path == "" {
		return nil, nil
	}
	t := &Texts{path: path}
	if _, err := t.read(Default); err != nil {
		return nil, fmt.Errorf("welcome: welcome.welcome_message_file: %w", err)
	}
	return t, nil
}

// file is the path of name's text.
func (t *Texts) file(name string) string {
	return strings.ReplaceAll(t.path, "%d", name)
}

// Get is name's text as stored: ErrBadName for a name no file can have,
// ErrNoText when it has none.
func (t *Texts) Get(name string) ([]byte, error) {
	name = strings.ToLower(name)
	if name != Default && !namePattern.MatchString(name) {
		return nil, ErrBadName
	}
	if name != Default && !strings.Contains(t.path, "%d") {
		return nil, fmt.Errorf("%s: %w", name, ErrNoText)
	}
	b, err := os.ReadFile(t.file(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s: %w", name, ErrNoText)
	}
	return b, err
}

// List is the names that have a text, sorted.
func (t *Texts) List() ([]string, error) {
	if !strings.Contains(t.path, "%d") {
		if _, err := os.Stat(t.path); err != nil {
			return nil, err
		}
		return []string{Default}, nil
	}
	prefix, suffix, _ := strings.Cut(t.path, "%d")
	matches, err := filepath.Glob(t.file("*"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range matches {
		name := strings.TrimSuffix(strings.TrimPrefix(m, prefix), suffix)
		if name == Default || namePattern.MatchString(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// read is name's text, refused when it does not parse.
func (t *Texts) read(name string) ([]byte, error) {
	p := t.file(name)
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	if err := parse(b); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return b, nil
}

// For is the text for domain: its own file, else the default one.
func (t *Texts) For(domain string) ([]byte, error) {
	domain = strings.ToLower(domain)
	if strings.Contains(t.path, "%d") && namePattern.MatchString(domain) {
		b, err := t.read(domain)
		if !errors.Is(err, fs.ErrNotExist) {
			return b, err
		}
	}
	return t.read(Default)
}

// Saver adds the built message to INBOX and returns its UID.
type Saver func(msg []byte) (uint32, error)

// Send welcomes user, under the caller's lock on locks.WelcomeKey(user). The
// text is read before anything is written. With no entry, "pending" is written,
// the message saved and "welcomed" written. A "pending" entry, left by a call
// that failed after it, is finished: INBOX is searched for the welcome's
// Message-ID, and the message is saved again only when it is not there. A save
// the quota refused removes "pending", as nothing was written.
func Send(ctx context.Context, d dict.Dict, op *dict.OpSettings, t *Texts, box mailbox.Box, user string, save Saver) (uint32, error) {
	state, err := readState(ctx, d, op)
	if err != nil {
		return 0, fmt.Errorf("welcome: read entry: %w", err)
	}
	if state == stateWelcomed {
		return 0, ErrWelcomed
	}
	raw, err := t.For(domainOf(user))
	if err != nil {
		return 0, fmt.Errorf("welcome: text: %w", err)
	}
	if state == statePending {
		uid, err := findMessageID(box, messageID(user))
		if err != nil {
			return 0, fmt.Errorf("welcome: search INBOX: %w", err)
		}
		if uid != 0 {
			return uid, mark(ctx, d, op, stateWelcomed)
		}
	} else if err := mark(ctx, d, op, statePending); err != nil {
		return 0, err
	}
	if err := locks.Check(); err != nil {
		return 0, fmt.Errorf("welcome: %w", err)
	}
	uid, err := save(build(fill(raw, user), messageID(user), time.Now()))
	var refused *mailops.RefusedError
	if errors.As(err, &refused) {
		if uerr := unmark(ctx, d, op); uerr != nil {
			return 0, errors.Join(err, uerr)
		}
		return 0, err
	}
	if err != nil {
		return 0, err
	}
	return uid, mark(ctx, d, op, stateWelcomed)
}

// findMessageID is the UID of the INBOX message with Message-ID id, 0 when
// none has it. Each message's header alone is read.
func findMessageID(box mailbox.Box, id string) (uint32, error) {
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		return 0, err
	}
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		return 0, err
	}
	want := "<" + strings.ToLower(id) + ">"
	for _, m := range msgs {
		rc, err := box.OpenMessage("INBOX", m)
		if err != nil {
			return 0, err
		}
		got, err := headerMessageID(rc)
		rc.Close() //nolint:errcheck // read only
		if err != nil {
			return 0, err
		}
		if got == want {
			return m.UID, nil
		}
	}
	return 0, nil
}

// headerMessageID reads r to the end of the header and returns its
// Message-ID, lower case, or "".
func headerMessageID(r io.Reader) (string, error) {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		t := strings.TrimRight(line, "\r\n")
		if t == "" {
			return "", nil
		}
		if name, v, ok := strings.Cut(t, ":"); ok && strings.EqualFold(strings.TrimSpace(name), "message-id") {
			return strings.ToLower(strings.TrimSpace(v)), nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return "", nil
			}
			return "", err
		}
	}
}

// readState is the entry's state, "" with no entry.
func readState(ctx context.Context, d dict.Dict, op *dict.OpSettings) (string, error) {
	v, found, err := d.Lookup(ctx, op, Entry)
	if err != nil || !found || len(v) == 0 {
		return "", err
	}
	state, _, _ := strings.Cut(string(v[0]), " ")
	return state, nil
}

// mark writes state with the time, after the lock is checked.
func mark(ctx context.Context, d dict.Dict, op *dict.OpSettings, state string) error {
	return write(ctx, d, op, func(tx dict.Tx) error {
		return tx.Set(Entry, []byte(state+" "+time.Now().UTC().Format(time.RFC3339)))
	})
}

// unmark removes the entry, after the lock is checked.
func unmark(ctx context.Context, d dict.Dict, op *dict.OpSettings) error {
	return write(ctx, d, op, func(tx dict.Tx) error { return tx.Unset(Entry) })
}

func write(ctx context.Context, d dict.Dict, op *dict.OpSettings, change func(dict.Tx) error) error {
	tx, err := d.Begin(ctx, op)
	if err != nil {
		return fmt.Errorf("welcome: entry: %w", err)
	}
	if err := change(tx); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("welcome: entry: %w", err)
	}
	if err := locks.Check(); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("welcome: entry: %w", err)
	}
	res, err := tx.Commit()
	if err != nil {
		return fmt.Errorf("welcome: entry commit: %w", err)
	}
	if res != dict.CommitOK {
		return fmt.Errorf("welcome: entry commit: %v", res)
	}
	return nil
}

func domainOf(user string) string {
	if i := strings.LastIndexByte(user, '@'); i >= 0 {
		return user[i+1:]
	}
	return ""
}

// fill puts the user in for %u, the local part for %n and the domain for %d,
// and one % for %%. Any other % stays as written, so a link escaped as %d0%bf
// keeps its bytes when written %%d0%bf.
func fill(raw []byte, user string) []byte {
	local, domain := user, domainOf(user)
	if i := strings.LastIndexByte(user, '@'); i >= 0 {
		local = user[:i]
	}
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '%' || i+1 == len(raw) {
			out = append(out, raw[i])
			continue
		}
		switch raw[i+1] {
		case 'u':
			out = append(out, user...)
		case 'n':
			out = append(out, local...)
		case 'd':
			out = append(out, domain...)
		case '%':
			out = append(out, '%')
		default:
			out = append(out, raw[i])
			continue
		}
		i++
	}
	return out
}

// parse checks that raw is a message with a header block and a body.
func parse(raw []byte) error {
	_, err := mail.ReadMessage(bytes.NewReader(raw))
	return err
}

// build gives the message CRLF line ends and its own Date and Message-ID.
func build(raw []byte, id string, now time.Time) []byte {
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n", "\r\n")
	head, body, _ := strings.Cut(text, "\r\n\r\n")
	var b strings.Builder
	b.WriteString("Date: " + now.Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: <" + id + ">\r\n")
	dropping := false
	for _, line := range strings.Split(head, "\r\n") {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if !dropping {
				b.WriteString(line + "\r\n")
			}
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		n := strings.ToLower(strings.TrimSpace(name))
		if dropping = n == "date" || n == "message-id"; !dropping {
			b.WriteString(line + "\r\n")
		}
	}
	b.WriteString("\r\n" + body)
	return []byte(b.String())
}

// messageID is the welcome's Message-ID for user, the same every time, so a
// retry finds the message an earlier call added.
func messageID(user string) string {
	domain := domainOf(user)
	if domain == "" {
		domain = "localhost"
	}
	sum := sha256.Sum256([]byte(user))
	return "welcome." + hex.EncodeToString(sum[:12]) + "@" + domain
}
