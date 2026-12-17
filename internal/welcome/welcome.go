// Package welcome puts a welcome message into a new mailbox at its first open,
// once per user. Whom it welcomed is kept in the METADATA dict under yarilo's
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
	"log/slog"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/internal/storage/mailops"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Entry is the user's welcome record in the METADATA dict: "pending <time>"
// while the message is being added, "welcomed <time>" once it is, "skipped
// <time>" for a mailbox that already held mail. Only pending is ever replaced.
const Entry = "priv/vendor/yarilo/pvt/welcome"

// The entry's states.
const (
	statePending  = "pending"
	stateWelcomed = "welcomed"
	stateSkipped  = "skipped"
)

// defaultDomain stands for %d in the message path when a domain has no file.
const defaultDomain = "default"

var failures = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "yarilo",
	Name:      "welcome_failures_total",
	Help:      "Welcome steps that failed, by step; the session goes on and the next open tries again.",
}, []string{"step"})

// Welcome is one process's welcome. A nil *Welcome is off: Ensure reads nothing.
type Welcome struct {
	dict      dict.Dict
	locker    locks.Locker
	ttl, wait time.Duration
	path      string
	fallback  []byte
}

// New reads and parses the default message at start, so a process with a
// message it cannot use does not start. Nil when the message file is not set.
func New(c config.WelcomeConfig, d dict.Dict, l locks.Locker) (*Welcome, error) {
	if c.MessageFile == "" {
		return nil, nil
	}
	if d == nil {
		return nil, errors.New("welcome: welcome.welcome_message_file needs dicts.metadata, and this process has none")
	}
	if l == nil {
		return nil, errors.New("welcome: welcome.welcome_message_file needs the locks service, and this process has none")
	}
	def := strings.ReplaceAll(c.MessageFile, "%d", defaultDomain)
	raw, err := os.ReadFile(def)
	if err != nil {
		return nil, fmt.Errorf("welcome: welcome.welcome_message_file: %w", err)
	}
	if err := parse(raw); err != nil {
		return nil, fmt.Errorf("welcome: welcome.welcome_message_file %s: %w", def, err)
	}
	return &Welcome{
		dict: d, locker: l, path: c.MessageFile, fallback: raw,
		ttl:  time.Duration(c.LockTTL) * time.Second,
		wait: time.Duration(c.LockWait) * time.Second,
	}, nil
}

// Ensure gives a new mailbox its welcome. With no entry, an INBOX whose
// UIDNEXT is 1 gets the message, written as pending before the append and
// welcomed after it; any other INBOX is skipped. A pending entry, left by an
// append that failed or a process that died, is finished: the message is
// looked for by its Message-ID, which comes from the user, and added again
// only when it is not there. Every step that fails is a Warn and a count; the
// next open tries again, and the session goes on.
func (w *Welcome) Ensure(ctx context.Context, cfg mailops.Config, box mailbox.Box, ui *mailbox.UserInfo) {
	if w == nil || ui == nil {
		return
	}
	op := &dict.OpSettings{Username: ui.Username, HomeDir: ui.Home}
	if state, err := w.state(ctx, op); err != nil {
		w.fail("read", ui.Username, err)
		return
	} else if state == stateWelcomed || state == stateSkipped {
		return
	}
	h, err := locks.Take(locks.WithSite(ctx, "welcome"), w.locker, locks.WelcomeKey(ui.Username), locks.Owner(ui.Username, ui.LockID()), w.ttl, w.wait)
	if err != nil {
		w.fail("lock", ui.Username, err)
		return
	}
	defer h.Release() //nolint:errcheck // the entry is written; the lock expires on its own
	state, err := w.state(ctx, op)
	if err != nil {
		w.fail("read", ui.Username, err)
		return
	}
	if state == stateWelcomed || state == stateSkipped {
		return
	}
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		w.fail("inbox", ui.Username, err)
		return
	}
	switch {
	case state == statePending:
		found, err := hasMessageID(box, f, messageID(ui.Username))
		if err != nil {
			w.fail("find", ui.Username, err)
			return
		}
		if found {
			w.finish(ctx, op, ui.Username, stateWelcomed)
			return
		}
	case f.NextUID > 1:
		w.finish(ctx, op, ui.Username, stateSkipped)
		return
	default:
		if err := w.mark(ctx, op, statePending); err != nil {
			w.fail("entry", ui.Username, err)
			return
		}
	}
	// A lock lost while waiting on the store lets the other session in: write nothing.
	if err := locks.Check(); err != nil {
		w.fail("lock", ui.Username, err)
		return
	}
	msg := w.message(ui.Username, time.Now())
	ops := mailops.New(cfg, box, ui)
	_, err = ops.Save(box, "INBOX", f, mailops.SaveRequest{Body: bytes.NewReader(msg), Size: int64(len(msg))})
	ops.FlushCounts()
	if err != nil {
		w.fail("append", ui.Username, err)
		return
	}
	w.finish(ctx, op, ui.Username, stateWelcomed)
}

// finish writes the entry's last state.
func (w *Welcome) finish(ctx context.Context, op *dict.OpSettings, user, state string) {
	if err := w.mark(ctx, op, state); err != nil {
		w.fail("entry", user, err)
		return
	}
	slog.Info("welcome: "+state, "user", user)
}

// hasMessageID answers whether folder f holds a message with Message-ID id,
// reading each message's header only. It runs for a pending entry alone.
func hasMessageID(box mailbox.Box, f *mailbox.Folder, id string) (bool, error) {
	msgs, err := box.Messages(f.ID, mailbox.SeqSet{{From: 1, To: 0}})
	if err != nil {
		return false, err
	}
	want := "<" + strings.ToLower(id) + ">"
	for _, m := range msgs {
		rc, err := box.OpenMessage("INBOX", m)
		if err != nil {
			return false, err
		}
		got, err := headerMessageID(rc)
		rc.Close() //nolint:errcheck
		if err != nil {
			return false, err
		}
		if got == want {
			return true, nil
		}
	}
	return false, nil
}

// headerMessageID reads r up to the end of the header and returns its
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

// MarkSkipped writes "skipped" for user without a message: a mailbox brought
// in from elsewhere is not new.
func MarkSkipped(ctx context.Context, d dict.Dict, user, home string) error {
	return mark(ctx, d, &dict.OpSettings{Username: user, HomeDir: home}, stateSkipped)
}

// state is the entry's state, "" with no entry.
func (w *Welcome) state(ctx context.Context, op *dict.OpSettings) (string, error) {
	v, found, err := w.dict.Lookup(ctx, op, Entry)
	if err != nil || !found || len(v) == 0 {
		return "", err
	}
	state, _, _ := strings.Cut(string(v[0]), " ")
	return state, nil
}

func (w *Welcome) mark(ctx context.Context, op *dict.OpSettings, state string) error {
	return mark(ctx, w.dict, op, state)
}

func mark(ctx context.Context, d dict.Dict, op *dict.OpSettings, state string) error {
	tx, err := d.Begin(ctx, op)
	if err != nil {
		return err
	}
	if err := tx.Set(Entry, []byte(state+" "+time.Now().UTC().Format(time.RFC3339))); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := locks.Check(); err != nil {
		_ = tx.Rollback()
		return err
	}
	res, err := tx.Commit()
	if err != nil {
		return err
	}
	if res != dict.CommitOK {
		return fmt.Errorf("welcome: entry commit: %v", res)
	}
	return nil
}

func (w *Welcome) fail(step, user string, err error) {
	failures.WithLabelValues(step).Inc()
	slog.Warn("welcome: "+step+" failed; the next open tries again", "user", user, "err", err)
}

// message is the domain's text, or the default one, filled for user, with its
// own Date and Message-ID.
func (w *Welcome) message(user string, now time.Time) []byte {
	raw := w.fallback
	domain := ""
	if i := strings.LastIndexByte(user, '@'); i >= 0 {
		domain = user[i+1:]
	}
	if domain != "" && strings.Contains(w.path, "%d") {
		p := strings.ReplaceAll(w.path, "%d", domain)
		switch b, err := os.ReadFile(p); {
		case err == nil && parse(b) == nil:
			raw = b
		case err == nil:
			w.fail("domain_file", user, fmt.Errorf("%s: %w", p, parse(b)))
		case !errors.Is(err, fs.ErrNotExist):
			w.fail("domain_file", user, err)
		}
	}
	return build(fill(raw, user), messageID(user), now)
}

// fill puts the user in for %u, the local part for %n and the domain for %d,
// and one % for %%. Any other % stays as written: a text knows only the user,
// and a link escaped as %d0%bf would lose its bytes to a wider set.
func fill(raw []byte, user string) []byte {
	local, domain := user, ""
	if i := strings.LastIndexByte(user, '@'); i >= 0 {
		local, domain = user[:i], user[i+1:]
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

// messageID is the welcome's Message-ID for user, the same every time: a
// retry finds the message an earlier attempt added by it.
func messageID(user string) string {
	domain := "localhost"
	if i := strings.LastIndexByte(user, '@'); i >= 0 && i < len(user)-1 {
		domain = user[i+1:]
	}
	sum := sha256.Sum256([]byte(user))
	return "welcome." + hex.EncodeToString(sum[:12]) + "@" + domain
}
