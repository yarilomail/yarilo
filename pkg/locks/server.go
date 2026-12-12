package locks

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server is the wire-level locks server. It is transport-agnostic - call
// Serve with any net.Listener (Unix socket for embedded, TLS-wrapped TCP
// for remote). All state lives in the supplied Backend.
type Server struct {
	backend Backend
	logger  *slog.Logger
	metrics *Metrics
	// generation names the lock state this server serves, told to every client
	// at handshake (#2425).
	generation string

	closing chan struct{}
	closeMu sync.Mutex

	// conns are the open connections, so a shutdown can end the reads that
	// are waiting for the next command on a kept connection (#1875).
	connMu sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool

	wg sync.WaitGroup
}

// NewServer constructs a Server around a Backend. The Backend's lifecycle is
// owned by the caller - Server.Close does not call backend.Close.
//
// A nil metrics argument means "no metrics" - the Metrics methods are
// nil-safe. Tests and benchmarks that spin up many servers should pass nil
// to avoid duplicate-registration panics on prometheus.DefaultRegisterer.
func NewServer(backend Backend, logger *slog.Logger, metrics *Metrics) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		backend:    backend,
		logger:     logger,
		metrics:    metrics,
		generation: generationOf(backend, logger),
		closing:    make(chan struct{}),
	}
}

// generationOf names the backend's lock state: the store's own name when it
// keeps state past a restart, a new one per process when the state lives and
// dies with it. Unnamed, clients keep their holds until a renew fails.
func generationOf(b Backend, logger *slog.Logger) string {
	g, ok := b.(interface {
		Generation(context.Context) (string, error)
	})
	if !ok {
		return NewID()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gen, err := g.Generation(ctx)
	if err != nil {
		logger.Warn("locks: the store did not name its generation; clients learn of a lost state at renew", "err", err)
		return ""
	}
	return gen
}

// Serve accepts connections on ln until ctx is cancelled or ln.Accept errors
// terminally. ln is closed by Serve before returning.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	defer func() { _ = ln.Close() }()

	go func() {
		select {
		case <-ctx.Done():
		case <-s.closing:
		}
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				s.wg.Wait()
				return nil
			}
			s.logger.Error("locks: accept failed", "err", err)
			return fmt.Errorf("locks/server: accept: %w", err)
		}
		if testBeforeHandlerAdd != nil {
			testBeforeHandlerAdd()
		}
		if !s.addHandler() {
			// Close has begun waiting; registering now would add to a
			// WaitGroup whose Wait is already in flight, which panics.
			_ = conn.Close()
			continue
		}
		go func() {
			defer s.wg.Done()
			s.handleConn(ctx, conn)
		}()
	}
}

// addHandler registers one handler unless Close has started, so an Add can
// never race the Wait it is already running.
func (s *Server) addHandler() bool {
	s.closeMu.Lock()
	defer s.closeMu.Unlock()
	if s.closed {
		return false
	}
	s.wg.Add(1)
	return true
}

// testBeforeHandlerAdd runs between accepting a connection and registering its
// handler. Test seam: the window Close's Wait falls into.
var testBeforeHandlerAdd func()

// SetTestBeforeHandlerAdd arms that seam and returns a function disarming it.
func SetTestBeforeHandlerAdd(fn func()) func() {
	testBeforeHandlerAdd = fn
	return func() { testBeforeHandlerAdd = nil }
}

// Close stops accepting new connections and waits for in-flight handlers to
// drain. Idempotent.
func (s *Server) Close() {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	close(s.closing)
	s.closeMu.Unlock()
	// A client keeps its connections now (#1875), so a reader blocked on the
	// next command would hold the shutdown open until the peer went away. The
	// deadline in the past ends those reads; the loops then see s.closing.
	s.unblockConns()
	s.wg.Wait()
}

// trackConn and untrackConn keep the open connections so shutdown can unblock
// their readers.
func (s *Server) trackConn(conn net.Conn) {
	s.connMu.Lock()
	if s.conns == nil {
		s.conns = map[net.Conn]struct{}{}
	}
	s.conns[conn] = struct{}{}
	s.connMu.Unlock()
}

func (s *Server) untrackConn(conn net.Conn) {
	s.connMu.Lock()
	delete(s.conns, conn)
	s.connMu.Unlock()
}

func (s *Server) unblockConns() {
	s.connMu.Lock()
	for conn := range s.conns {
		_ = conn.SetReadDeadline(time.Now().Add(-time.Second))
	}
	s.connMu.Unlock()
}

// handleConn serves a single connection.
//
// Protocol: handshake (VERSION exchange) → command loop. A connection that
// invokes SUBSCRIBE leaves the command loop and streams events until the
// peer closes the conn or its subscription context is cancelled.
func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	s.trackConn(conn)
	defer func() {
		s.untrackConn(conn)
		_ = conn.Close()
	}()
	peer := conn.RemoteAddr().String()
	r := newReader(conn)

	// A peer that closes before its first byte is a probe (the supervisor's
	// ready check, a kubelet's) or a dial it gave up, not a failed handshake:
	// nobody can act on a warning about it. A partial version line, garbage
	// or another version is still a WARN.
	if _, err := r.br.Peek(1); errors.Is(err, io.EOF) {
		s.metrics.incSilentConn()
		s.logger.Debug("locks: connection closed before its first byte", "peer", peer)
		return
	}
	if err := s.handshake(r, conn); err != nil {
		s.logger.Warn("locks: handshake failed", "peer", peer, "err", err)
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closing:
			return
		default:
		}

		fields, err := r.readFields()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				s.logger.Debug("locks: read failed", "peer", peer, "err", err)
			}
			return
		}
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case cmdLock:
			s.handleLock(ctx, conn, fields, peer)
		case cmdLockWait:
			// The wait watched the connection and let it go before answering,
			// so the reader is the command loop's again (#1875).
			if !s.handleLockWait(ctx, conn, fields, peer, false) {
				return
			}
		case cmdLockSharedWait:
			if !s.handleLockWait(ctx, conn, fields, peer, true) {
				return
			}
		case cmdLockShared:
			s.handleLockShared(ctx, conn, fields, peer)
		case cmdUnlock:
			s.handleUnlock(ctx, conn, fields, peer)
		case cmdLockEmit:
			s.handleLockEmit(ctx, conn, fields, peer)
		case cmdUnlockEmit:
			s.handleUnlockEmit(ctx, conn, fields, peer)
		case cmdRenew:
			s.handleRenew(ctx, conn, fields, peer)
		case cmdEmit:
			s.handleEmit(ctx, conn, fields, peer)
		case cmdSubscribe:
			s.handleSubscribe(ctx, conn, fields, peer)
			return // subscribe takes over the conn
		case cmdCounterInc:
			s.handleCounterInc(ctx, conn, fields, peer)
		default:
			_ = writeFields(conn, respError, "unknown_command")
		}
	}
}

func (s *Server) handshake(r *reader, w io.Writer) error {
	fields, err := r.readFields()
	if err != nil {
		return fmt.Errorf("locks/server: read version: %w", err)
	}
	if len(fields) != 2 || fields[0] != cmdVersion || fields[1] != protocolVersion {
		_ = writeFields(w, respError, "version_mismatch")
		return fmt.Errorf("locks/server: unexpected version frame %v: %w", fields, ErrProtocol)
	}
	if s.generation == "" {
		return writeFields(w, cmdVersion, protocolVersion, respOK)
	}
	return writeFields(w, cmdVersion, protocolVersion, respOK, s.generation)
}

func (s *Server) handleLock(ctx context.Context, w io.Writer, fields []string, peer string) {
	// Four fields is a client from before the site travelled: it gets a lock,
	// never a refusal, and its holder is recorded as unknown (#1676).
	if len(fields) != 4 && len(fields) != 5 {
		_ = writeFields(w, respError, "bad_lock")
		return
	}
	resource, owner := fields[1], fields[2]
	site := SiteUnknown
	if len(fields) == 5 && fields[4] != "" {
		site = fields[4]
	}
	ttl, err := parseTTL(fields[3])
	if err != nil {
		_ = writeFields(w, respError, "bad_ttl")
		return
	}
	start := time.Now()
	id, current, err := s.backend.Acquire(ctx, resource, owner, site, "", ttl)
	s.answerLock(w, peer, resource, owner, site, id, current, time.Since(start).Seconds(), err)
}

// answerLock writes an exclusive acquisition's answer and counts it.
func (s *Server) answerLock(w io.Writer, peer, resource, owner, site, id string, current Holder, dur float64, err error) {
	switch {
	case err == nil:
		s.metrics.observeAcquire(dur, "ok")
		s.logger.Debug("locks: acquired", "peer", peer, "resource", resource, "owner", owner, "site", site, "id", id, "dur_ms", dur*1000)
		_ = writeFields(w, respOK, id)
	case errors.Is(err, ErrBusy):
		s.metrics.observeAcquire(dur, "busy")
		s.metrics.incBusy()
		s.logger.Debug("locks: busy", "peer", peer, "resource", resource, "owner", owner,
			"held_by", current.Owner, "held_site", current.Site)
		_ = writeFields(w, respBusy, current.Owner, current.Site)
	default:
		s.metrics.observeAcquire(dur, "error")
		s.logger.Error("locks: acquire failed", "peer", peer, "resource", resource, "err", err)
		_ = writeFields(w, respError, "internal")
	}
}

func (s *Server) handleLockShared(ctx context.Context, w io.Writer, fields []string, peer string) {
	// Four fields is a client from before the site travelled: it gets a lock,
	// never a refusal, and its holder is recorded as unknown (#1676).
	if len(fields) != 4 && len(fields) != 5 {
		_ = writeFields(w, respError, "bad_lock")
		return
	}
	resource, owner := fields[1], fields[2]
	site := SiteUnknown
	if len(fields) == 5 && fields[4] != "" {
		site = fields[4]
	}
	ttl, err := parseTTL(fields[3])
	if err != nil {
		_ = writeFields(w, respError, "bad_ttl")
		return
	}
	start := time.Now()
	id, current, err := s.backend.AcquireShared(ctx, resource, owner, site, "", ttl)
	dur := time.Since(start).Seconds()
	switch {
	case err == nil:
		s.metrics.observeAcquire(dur, "ok")
		s.logger.Debug("locks: acquired shared", "peer", peer, "resource", resource, "owner", owner, "site", site, "id", id, "dur_ms", dur*1000)
		_ = writeFields(w, respOK, id)
	case errors.Is(err, ErrBusy):
		s.metrics.observeAcquire(dur, "busy")
		s.metrics.incBusy()
		s.logger.Debug("locks: busy (shared)", "peer", peer, "resource", resource, "owner", owner,
			"held_by", current.Owner, "held_site", current.Site)
		_ = writeFields(w, respBusy, current.Owner, current.Site)
	default:
		s.metrics.observeAcquire(dur, "error")
		s.logger.Error("locks: acquire shared failed", "peer", peer, "resource", resource, "err", err)
		_ = writeFields(w, respError, "internal")
	}
}

func (s *Server) handleUnlock(ctx context.Context, w io.Writer, fields []string, peer string) {
	if len(fields) != 2 {
		_ = writeFields(w, respError, "bad_unlock")
		return
	}
	s.answerUnlock(w, peer, fields[1], s.backend.Release(ctx, fields[1]))
}

// answerUnlock writes a release's answer.
func (s *Server) answerUnlock(w io.Writer, peer, lockID string, err error) {
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// The holder came to release a lock that was already gone: it
			// expired, so nothing announced the resource as free (#1809).
			s.metrics.incExpiredUnreleased()
			s.logger.Debug("locks: released a lock that had already expired", "peer", peer, "id", lockID)
			_ = writeFields(w, respNotFound)
			return
		}
		s.logger.Error("locks: release failed", "peer", peer, "err", err)
		_ = writeFields(w, respError, "internal")
		return
	}
	s.logger.Debug("locks: released", "peer", peer, "id", lockID)
	_ = writeFields(w, respOK)
}

func (s *Server) handleRenew(ctx context.Context, w io.Writer, fields []string, peer string) {
	if len(fields) != 3 {
		_ = writeFields(w, respError, "bad_renew")
		return
	}
	ttl, err := parseTTL(fields[2])
	if err != nil {
		_ = writeFields(w, respError, "bad_ttl")
		return
	}
	lockID := fields[1]
	if err := s.backend.Renew(ctx, lockID, ttl); err != nil {
		if errors.Is(err, ErrExpired) {
			s.metrics.incRenewFailed()
			_ = writeFields(w, respExpired)
			return
		}
		s.logger.Error("locks: renew failed", "peer", peer, "err", err)
		_ = writeFields(w, respError, "internal")
		return
	}
	s.logger.Debug("locks: renewed", "peer", peer, "id", lockID)
	_ = writeFields(w, respOK)
}

// handleCounterInc processes COUNTER-INC\t<key>\t<delta>\n and
// replies OK\t<new_value>\n. delta may be negative (callers can
// reset a counter via two INCRs around its current value); zero
// deltas are still valid and act as a no-op read.
func (s *Server) handleCounterInc(ctx context.Context, w io.Writer, fields []string, peer string) {
	if len(fields) != 3 {
		_ = writeFields(w, respError, "bad_counter_inc")
		return
	}
	delta, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		_ = writeFields(w, respError, "bad_delta")
		return
	}
	v, err := s.backend.IncrementCounter(ctx, fields[1], delta)
	if err != nil {
		s.logger.Error("locks: counter inc failed", "peer", peer, "key", fields[1], "err", err)
		_ = writeFields(w, respError, "internal")
		return
	}
	_ = writeFields(w, respOK, strconv.FormatInt(v, 10))
}

// eventsFor is one emitted event as published: on its resource, and on the
// account's channel with the key in front of the payload. The writer sends one
// event, and both go to the store in one trip.
func eventsFor(resource, t, payload string) ([]Event, string) {
	evs := []Event{{Resource: resource, Type: EventType(t), Payload: payload}}
	user := accountOf(resource)
	if user != "" {
		evs = append(evs, Event{Resource: AccountKey(user), Type: EventType(t), Payload: resource + "\x00" + payload})
	}
	return evs, user
}

// handleLockEmit is LOCK with an event published before the lock is tried:
//
//	LOCK-EMIT <resource> <owner> <ttl> <site> <ev-resource> <ev-type> <ev-payload>
//
// It answers as LOCK does; the event went out whatever the answer (#2787).
func (s *Server) handleLockEmit(ctx context.Context, w io.Writer, fields []string, peer string) {
	if len(fields) != 8 {
		_ = writeFields(w, respError, "bad_lock")
		return
	}
	resource, owner, site := fields[1], fields[2], fields[4]
	if site == "" {
		site = SiteUnknown
	}
	ttl, err := parseTTL(fields[3])
	if err != nil {
		_ = writeFields(w, respError, "bad_ttl")
		return
	}
	evs, _ := eventsFor(fields[5], fields[6], fields[7])
	start := time.Now()
	id, current, err := s.backend.AcquireEmit(ctx, resource, owner, site, ttl, evs)
	s.answerLock(w, peer, resource, owner, site, id, current, time.Since(start).Seconds(), err)
}

// handleUnlockEmit is UNLOCK with an event published after the release:
//
//	UNLOCK-EMIT <id> <ev-resource> <ev-type> <ev-payload>
func (s *Server) handleUnlockEmit(ctx context.Context, w io.Writer, fields []string, peer string) {
	if len(fields) != 5 {
		_ = writeFields(w, respError, "bad_unlock")
		return
	}
	evs, _ := eventsFor(fields[2], fields[3], fields[4])
	s.answerUnlock(w, peer, fields[1], s.backend.ReleaseEmit(ctx, fields[1], evs))
}

func (s *Server) handleEmit(ctx context.Context, w io.Writer, fields []string, peer string) {
	if len(fields) != 4 {
		_ = writeFields(w, respError, "bad_emit")
		return
	}
	evs, user := eventsFor(fields[1], fields[2], fields[3])
	errs := s.backend.PublishAll(ctx, evs)
	if errs[0] != nil {
		s.logger.Error("locks: publish failed", "peer", peer, "err", errs[0])
		_ = writeFields(w, respError, "internal")
		return
	}
	if len(errs) > 1 && errs[1] != nil {
		s.logger.Warn("locks: account publish failed", "peer", peer, "user", user, "err", errs[1])
	}
	_ = writeFields(w, respOK)
}

func (s *Server) handleSubscribe(ctx context.Context, conn net.Conn, fields []string, peer string) {
	if len(fields) != 2 {
		_ = writeFields(conn, respError, "bad_subscribe")
		return
	}
	resource := fields[1]
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, release, err := s.backend.Subscribe(subCtx, resource)
	if err != nil {
		s.logger.Error("locks: subscribe failed", "peer", peer, "resource", resource, "err", err)
		_ = writeFields(conn, respError, "internal")
		return
	}
	defer release()
	if err := writeFields(conn, respOK); err != nil {
		return
	}
	// Detect peer close so we exit even with no events flowing.
	go func() {
		buf := make([]byte, 1)
		_, _ = conn.Read(buf)
		cancel()
	}()
	for {
		select {
		case evt, ok := <-ch:
			if !ok {
				return
			}
			if strings.HasPrefix(resource, accountPrefix) {
				evt.Resource, evt.Payload, _ = strings.Cut(evt.Payload, "\x00")
			}
			if err := writeFields(conn, respEvent, evt.Resource, string(evt.Type), evt.Payload); err != nil {
				return
			}
		case <-subCtx.Done():
			return
		case <-s.closing:
			return
		}
	}
}

// ListenUnix opens a Unix socket listener. Caller is responsible for removing
// any stale socket at path before calling.
func ListenUnix(path string) (net.Listener, error) {
	ln, err := new(net.ListenConfig).Listen(context.Background(), "unix", path)
	if err != nil {
		return nil, fmt.Errorf("locks/server: listen unix %q: %w", path, err)
	}
	return ln, nil
}

// ListenTLS opens a TCP listener wrapped in mTLS using the supplied config.
func ListenTLS(addr string, tlsCfg *tls.Config) (net.Listener, error) {
	if tlsCfg == nil {
		return nil, fmt.Errorf("locks/server: nil tls config for remote mode")
	}
	ln, err := tls.Listen("tcp", addr, tlsCfg)
	if err != nil {
		return nil, fmt.Errorf("locks/server: listen tls %q: %w", addr, err)
	}
	return ln, nil
}
