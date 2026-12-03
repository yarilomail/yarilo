// Package authtoken implements the one-time session token store used by
// yarilo-auth to hand off authenticated sessions to backend pods without
// replaying credentials.
//
// Flow:
//  1. Login pod authenticates the client via the yarilo-auth AUTH command.
//  2. On success yarilo-auth issues a token (Store.Issue) and returns it in
//     the OK response as "token=<hex>".
//  3. Login pod forwards the token to the backend in the preamble
//     (XCLIENT TOKEN=<hex>).
//  4. Backend calls yarilo-auth VERIFY <id> <token>.
//  5. Store.Validate consumes the token (one-time) and returns the bound
//     username and session ID so the backend can enter authenticated state
//     without running passdb again.
package authtoken

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

type entry struct {
	username  string
	sessionID string
	service   string
	expiresAt time.Time
}

// Store issues session tokens (32 random bytes, hex), valid for the TTL until the
// backend whose session opened consumes it (#2259); a sweeper purges the rest.
type Store struct {
	mu      sync.Mutex
	entries map[string]*entry
	ttl     time.Duration
	done    chan struct{}
}

// New returns a ready-to-use Store.
func New(ttl time.Duration) *Store {
	s := &Store{
		entries: make(map[string]*entry),
		ttl:     ttl,
		done:    make(chan struct{}),
	}
	go s.sweep()
	return s
}

// Close stops the background sweeper.
func (s *Store) Close() {
	close(s.done)
}

// Issue generates a token bound to username, sessionID, and service. The caller
// must propagate the token to the backend before the TTL elapses.
func (s *Store) Issue(username, sessionID, service string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	s.entries[tok] = &entry{
		username:  username,
		sessionID: sessionID,
		service:   service,
		expiresAt: time.Now().Add(s.ttl),
	}
	s.mu.Unlock()
	return tok, nil
}

// Validate returns what tok is bound to and leaves it for a retry after a backend
// that died before its greeting; ok is false when unknown, consumed or expired.
func (s *Store) Validate(tok string) (username, sessionID, service string, ok bool) {
	s.mu.Lock()
	e, exists := s.entries[tok]
	s.mu.Unlock()
	if !exists || time.Now().After(e.expiresAt) {
		return "", "", "", false
	}
	return e.username, e.sessionID, e.service, true
}

// ConsumeAll is Consume for each of toks, under one lock.
func (s *Store) ConsumeAll(toks []string) []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]bool, len(toks))
	for i, tok := range toks {
		_, out[i] = s.entries[tok]
		delete(s.entries, tok)
	}
	return out
}

// Consume removes tok once a session it opened is established, so it cannot
// open a second one. Reports whether it was there.
func (s *Store) Consume(tok string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, exists := s.entries[tok]
	delete(s.entries, tok)
	return exists
}

func (s *Store) sweep() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			now := time.Now()
			s.mu.Lock()
			for tok, e := range s.entries {
				if now.After(e.expiresAt) {
					delete(s.entries, tok)
				}
			}
			s.mu.Unlock()
		case <-s.done:
			return
		}
	}
}
