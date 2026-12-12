package mailcrypt

import (
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"filippo.io/age"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/yarilomail/yarilo/v2/internal/mailcrypt/refstream"
)

var (
	metricKeysGenerated = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_keys_generated_total",
		Help: "Keys made under keys: folder, by kind (folder, user) and reason: first (a folder's at its first save, a user's at its first folder key, upload or login), new_user_key (a folder's active key replaced because the user key it was wrapped to is no longer the user's), command (crypt folder-key or user-key generate).",
	}, []string{"kind", "reason"})
	metricKeysDropped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mailbox_crypt_folder_keys_dropped_total",
		Help: "Old folder keys removed by crypt folder-key drop, with every sharee's copy, after no message was found sealed to them.",
	})
	metricShares = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_shares_total",
		Help: "Copies of folder keys for grantees (§14.7), by op (grant, revoke, refused, missing: a first save that could not make one; failed: a folder whose copies could not be synced after an ACL write, kind folder; lost: a reader crypt shares sync found will lose the folder at the move to password) and grantee kind (user, keyless, anyone, group, folder).",
	}, []string{"op", "kind"})
	metricKeyUnwrap = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_key_unwrap_total",
		Help: "Keys unwrapped from the key files, past the caches, by kind (folder, user) and result: ok, old_user_key (a folder key wrapped to a user key the user no longer has), wrong_password, public_mismatch (the private half unwrapped does not match the public half on file), failed.",
	}, []string{"kind", "result"})
	metricRewrapped = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mailbox_crypt_rewrapped_total",
		Help: "Folder key files and copies re-wrapped to a new user key by crypt user-key generate --rewrap-folders or rewrap.",
	})
	metricPasswordDerive = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "mailbox_crypt_password_derivation_seconds",
		Help:    "Time of one scrypt derivation of a user key from the login password, under user_key: password.",
		Buckets: prometheus.ExponentialBuckets(0.01, 2, 10),
	})
	metricPasswordWait = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "mailbox_crypt_password_derivation_wait_seconds",
		Help:    "Time a login waited for a derivation slot (storage.mail_crypt.password_derivations).",
		Buckets: prometheus.ExponentialBuckets(0.001, 4, 10),
	})
	metricUserKeyLocked = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mail_crypt_user_key_locked_total",
		Help: "Logins whose password did not open the user key under user_key: password: reading stays locked for that session.",
	})
	metricLocked = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_locked_total",
		Help: "Bodies a path without the login password could not open under user_key: password, by path.",
	}, []string{"path"})
	metricSealed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_sealed_total",
		Help: "Message bodies encrypted on save, by driver.",
	}, []string{"driver"})
	metricOpened = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_opened_total",
		Help: "Message bodies opened, by driver and stored format: plain, age, or reference (a store taken from another server's disk).",
	}, []string{"driver", "format"})
	metricFailed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_failed_total",
		Help: "Bodies the layer refused, by driver, operation (seal, open, read, size) and reason: no-key, locked (a user key this caller does not hold, or no copy for a reader), integrity (a body that opened and did not verify), truncated, unsupported, planted, other.",
	}, []string{"driver", "op", "reason"})
	metricSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "mailbox_crypt_seconds",
		Help:    "Time to seal a body, or to open one up to its first byte, by operation and format.",
		Buckets: prometheus.ExponentialBuckets(0.00001, 4, 11),
	}, []string{"op", "format"})
	metricCacheBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "mailbox_crypt_cache_bytes",
		Help: "Decrypted reference-format bodies held in storage.mail_temp_dir by this process.",
	})
	metricKeyCache = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_key_cache_total",
		Help: "age file keys looked up in this process's key cache, by result: hit, or miss (unwrapped with the private key).",
	}, []string{"result"})
	metricReencrypted = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_reencrypted_total",
		Help: "Messages re-encryption rewrote, by driver and the state they were in: plain, other_key, current (to plain), reference.",
	}, []string{"driver", "from"})
	metricReencryptFailed = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_reencrypt_failed_total",
		Help: "Messages re-encryption left as they were, by driver and reason: verify, read, write, nospace, vanished, changed.",
	}, []string{"driver", "reason"})
	metricReencryptNoKey = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "mailbox_crypt_reencrypt_nokey_total",
		Help: "Messages re-encryption left untouched because no configured key opens them, by driver.",
	}, []string{"driver"})
	metricCacheBypass = promauto.NewCounter(prometheus.CounterOpts{
		Name: "mailbox_crypt_cache_bypass_total",
		Help: "Reference-format bodies read as a stream because storage.mail_crypt.reference_cache_size was full.",
	})
)

func kindName(k Kind) string {
	switch k {
	case Age:
		return "age"
	case Reference:
		return "reference"
	}
	return "plain"
}

// reason names a refusal for the failed counter.
func reason(err error) string {
	var noMatch *age.NoIdentityMatchError
	switch {
	case errors.Is(err, ErrPlanted):
		return "planted"
	case errors.Is(err, ErrUserKeyLocked), errors.Is(err, ErrNoShareCopy):
		// The key is there and this caller holds none of it: under password
		// a process without the session's key, or a reader without a copy.
		return "locked"
	case errors.Is(err, ErrNoKey), errors.Is(err, ErrKeyless), errors.As(err, &noMatch), errors.Is(err, refstream.ErrNoKey):
		return "no-key"
	case errors.Is(err, refstream.ErrIntegrity):
		return "integrity"
	case errors.Is(err, refstream.ErrTruncated), errors.Is(err, io.ErrUnexpectedEOF):
		return "truncated"
	case errors.Is(err, refstream.ErrUnsupported):
		return "unsupported"
	}
	return "other"
}

// countFailure records err under op and returns it.
func (l *Layer) countFailure(op string, err error) error {
	if err != nil {
		r := reason(err)
		// age's chunk and header errors are untyped: past the key, a body
		// that does not open or read is one that does not verify.
		if r == "other" && (op == "open" || op == "read") {
			r = "integrity"
		}
		metricFailed.WithLabelValues(l.driverName(), op, r).Inc()
		l.logFailure(op, r, err)
		if h := failureHook.Load(); h != nil {
			(*h)(op, r)
		}
	}
	return err
}

// failureHook is called with each counted failure, for a test that names the
// callers; nil in a process.
var failureHook atomic.Pointer[func(op, reason string)]

// HookFailuresForTest calls f with each failure the layer counts; nil stops
// it. Tests only.
func HookFailuresForTest(f func(op, reason string)) {
	if f == nil {
		failureHook.Store(nil)
		return
	}
	failureHook.Store(&f)
}

// FailedSize counts a plaintext size that could not be told; the driver
// lists the body as unknown.
func (l *Layer) FailedSize(err error) { _ = l.countFailure("size", err) }

func observe(op string, k Kind, start time.Time) {
	metricSeconds.WithLabelValues(op, kindName(k)).Observe(time.Since(start).Seconds())
}

// countingOpened counts the first read failure of an opened body: age and a
// reference body check integrity as they are read, after Open succeeded.
type countingOpened struct {
	Opened
	l      *Layer
	failed bool
}

func (c *countingOpened) note(err error) {
	if err != nil && !errors.Is(err, io.EOF) && !c.failed {
		c.failed = true
		// Past Open the stream is authenticated as it is read: a failure
		// that is not a cut file is a chunk or a tag that does not verify.
		_ = c.l.countFailure("read", err)
	}
}

func (c *countingOpened) Read(p []byte) (int, error) {
	n, err := c.Opened.Read(p)
	c.note(err)
	return n, err
}

func (c *countingOpened) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.Opened.ReadAt(p, off)
	c.note(err)
	return n, err
}

// SizeErr is the body's size or why it is not known, counted as a read
// failure; a body that cannot fail answers its Size.
func (c *countingOpened) SizeErr() (int64, error) {
	sr, ok := c.Opened.(interface{ SizeErr() (int64, error) })
	if !ok {
		return c.Opened.Size(), nil
	}
	n, err := sr.SizeErr()
	c.note(err)
	return n, err
}

// CountReencrypted counts one message rewritten from state from.
func CountReencrypted(driver string, from State) {
	metricReencrypted.WithLabelValues(driver, from.String()).Inc()
}

// CountReencryptFailed counts one message re-encryption left as it was.
func CountReencryptFailed(driver, reason string) {
	metricReencryptFailed.WithLabelValues(driver, reason).Inc()
}

// CountReencryptNoKey counts one message no configured key opens.
func CountReencryptNoKey(driver string) { metricReencryptNoKey.WithLabelValues(driver).Inc() }

// CountLocked counts a body path could not open because the user's key is
// locked (user_key: password); path is fts, backend_api, rebuild or fill.
func CountLocked(path string) { metricLocked.WithLabelValues(path).Inc() }

// CountShareLoss counts a reader a shares sync found will lose a folder at
// the move to user_key: password, by kind (anyone, group, keyless).
func CountShareLoss(kind string) { metricShares.WithLabelValues("lost", kind).Inc() }

// logFailure names the user and the folder of a body that did not open or
// read: a locked key is what a process without the session's key meets, at
// Debug; a body that opened and did not verify is damage, at Error.
func (l *Layer) logFailure(op, reason string, err error) {
	if op != "open" && op != "read" {
		return
	}
	var user, folder, dir string
	if l != nil {
		user, folder, dir = l.user, l.folder, l.dir
	}
	attrs := []any{"user", user, "folder", folder, "dir", dir, "driver", l.driverName(), "op", op, "reason", reason, "err", err}
	switch reason {
	case "locked":
		slog.Debug("mailcrypt: a body not opened, its key is locked", attrs...)
	case "integrity":
		slog.Error("mailcrypt: a body did not verify", attrs...)
	}
}
