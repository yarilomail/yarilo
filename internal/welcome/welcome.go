// Package welcome puts a welcome message into a new mailbox at its first open,
// once per user. Whom it welcomed is kept in the METADATA dict under yarilo's
// internal prefix, which no client can name.
package welcome

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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
	"github.com/yarilomail/yarilo/v2/pkg/dict/varexpand"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Entry is the user's welcome record in the METADATA dict: "welcomed <time>"
// or "skipped <time>" for a mailbox that already held mail.
const Entry = "priv/vendor/yarilo/pvt/welcome"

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

// Ensure welcomes ui once: a user with the entry costs one read; otherwise,
// under the user's welcome lock, an INBOX that never held mail gets the
// message, and the entry is written after it. A failure is logged and counted,
// and the next open tries again.
func (w *Welcome) Ensure(ctx context.Context, cfg mailops.Config, box mailbox.Box, ui *mailbox.UserInfo) {
	if w == nil || ui == nil {
		return
	}
	op := &dict.OpSettings{Username: ui.Username, HomeDir: ui.Home}
	if done, err := w.done(ctx, op); err != nil {
		w.fail("read", ui.Username, err)
		return
	} else if done {
		return
	}
	h, err := locks.Take(locks.WithSite(ctx, "welcome"), w.locker, locks.WelcomeKey(ui.Username), locks.Owner(ui.Username, ui.LockID()), w.ttl, w.wait)
	if err != nil {
		w.fail("lock", ui.Username, err)
		return
	}
	defer h.Release() //nolint:errcheck // the entry is written; the lock expires on its own
	if done, err := w.done(ctx, op); err != nil {
		w.fail("read", ui.Username, err)
		return
	} else if done {
		return
	}
	f, err := box.Folder("INBOX", 0)
	if err != nil {
		w.fail("inbox", ui.Username, err)
		return
	}
	state := "skipped"
	if f.NextUID <= 1 {
		msg := w.message(ui.Username, time.Now())
		// A lock lost while waiting on the store lets the other session in: write nothing.
		if err := locks.Check(); err != nil {
			w.fail("lock", ui.Username, err)
			return
		}
		ops := mailops.New(cfg, box, ui)
		_, err := ops.Save(box, "INBOX", f, mailops.SaveRequest{Body: bytes.NewReader(msg), Size: int64(len(msg))})
		ops.FlushCounts()
		if err != nil {
			w.fail("append", ui.Username, err)
			return
		}
		state = "welcomed"
	}
	if err := w.mark(ctx, op, state); err != nil {
		w.fail("entry", ui.Username, err)
		return
	}
	slog.Info("welcome: "+state, "user", ui.Username)
}

// MarkSkipped writes "skipped" for user without a message: a mailbox brought
// in from elsewhere is not new.
func MarkSkipped(ctx context.Context, d dict.Dict, user, home string) error {
	return mark(ctx, d, &dict.OpSettings{Username: user, HomeDir: home}, "skipped")
}

func (w *Welcome) done(ctx context.Context, op *dict.OpSettings) (bool, error) {
	_, found, err := w.dict.Lookup(ctx, op, Entry)
	return found, err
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
	return build([]byte(varexpand.Expand(string(raw), varexpand.Vars{Username: user})), domain, now)
}

// parse checks that raw is a message with a header block and a body.
func parse(raw []byte) error {
	_, err := mail.ReadMessage(bytes.NewReader(raw))
	return err
}

// build gives the message CRLF line ends and its own Date and Message-ID.
func build(raw []byte, domain string, now time.Time) []byte {
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n", "\r\n")
	head, body, _ := strings.Cut(text, "\r\n\r\n")
	var b strings.Builder
	b.WriteString("Date: " + now.Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: <" + messageID(domain) + ">\r\n")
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

func messageID(domain string) string {
	var r [12]byte
	_, _ = rand.Read(r[:])
	if domain == "" {
		domain = "localhost"
	}
	return "welcome." + hex.EncodeToString(r[:]) + "@" + domain
}
