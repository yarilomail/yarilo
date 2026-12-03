package authtoken

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	// defaultKeyPrefix namespaces token keys in Redis. It is the installation
	// boundary: two installations sharing one Redis must use distinct prefixes
	// or they collide on token keys (#939). Overridable via WithKeyPrefix.
	defaultKeyPrefix = "yarilo:authtoken:"
	opTimeout        = 5 * time.Second
)

// RedisOption tunes a RedisStore at construction, mirroring locks' options.
type RedisOption func(*RedisStore)

// WithKeyPrefix overrides the Redis key prefix. Empty is ignored (keeps the
// default), so a blank config value does not erase the namespace.
func WithKeyPrefix(p string) RedisOption {
	return func(s *RedisStore) {
		if p != "" {
			s.keyPrefix = p
		}
	}
}

type tokenPayload struct {
	Username  string `json:"u"`
	SessionID string `json:"s"`
	Service   string `json:"v"`
}

// RedisStore is a Redis-backed one-time token store.
// GETDEL provides atomic consume; Redis TTL replaces the background sweeper.
type RedisStore struct {
	client    redis.UniversalClient
	ttl       time.Duration
	keyPrefix string
}

// NewRedis returns a RedisStore. The caller owns the client lifecycle; Close is a no-op.
func NewRedis(client redis.UniversalClient, ttl time.Duration, opts ...RedisOption) *RedisStore {
	s := &RedisStore{client: client, ttl: ttl, keyPrefix: defaultKeyPrefix}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Issue generates a token bound to username, sessionID, and service, kept in
// Redis for the TTL so any replica validates it.
func (s *RedisStore) Issue(username, sessionID, service string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	payload, err := json.Marshal(tokenPayload{Username: username, SessionID: sessionID, Service: service})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if err := s.client.Set(ctx, s.keyPrefix+tok, payload, s.ttl).Err(); err != nil {
		return "", err
	}
	return tok, nil
}

// Validate returns what tok is bound to and leaves it for a retry; ok is false
// when unknown, consumed, expired or Redis did not answer.
func (s *RedisStore) Validate(tok string) (username, sessionID, service string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	val, err := s.client.Get(ctx, s.keyPrefix+tok).Result()
	if err != nil {
		return "", "", "", false
	}
	var p tokenPayload
	if err := json.Unmarshal([]byte(val), &p); err != nil {
		return "", "", "", false
	}
	return p.Username, p.SessionID, p.Service, true
}

// Consume removes tok once its session is established (#2259).
func (s *RedisStore) Consume(tok string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	n, err := s.client.Del(ctx, s.keyPrefix+tok).Result()
	return err == nil && n > 0
}

// ValidateAlong is Validate with one more key read in the same round trip to
// Redis: a delivery's token and its recipient's cached record (#2789). also
// is that key's value, alsoOK whether it was there.
func (s *RedisStore) ValidateAlong(tok, key string) (username, sessionID, service string, ok bool, also []byte, alsoOK bool) {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	var t, a *redis.StringCmd
	_, _ = s.client.Pipelined(ctx, func(p redis.Pipeliner) error {
		t = p.Get(ctx, s.keyPrefix+tok)
		a = p.Get(ctx, key)
		return nil
	})
	if b, err := a.Bytes(); err == nil {
		also, alsoOK = b, true
	}
	val, err := t.Result()
	if err != nil {
		return "", "", "", false, also, alsoOK
	}
	var p tokenPayload
	if err := json.Unmarshal([]byte(val), &p); err != nil {
		return "", "", "", false, also, alsoOK
	}
	return p.Username, p.SessionID, p.Service, true, also, alsoOK
}

// ConsumeAll removes toks in one pipeline, one round trip to Redis, and
// reports for each whether it was there. A failed pipeline reports none.
func (s *RedisStore) ConsumeAll(toks []string) []bool {
	out := make([]bool, len(toks))
	if len(toks) == 0 {
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	cmds := make([]*redis.IntCmd, len(toks))
	_, err := s.client.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, tok := range toks {
			cmds[i] = p.Del(ctx, s.keyPrefix+tok)
		}
		return nil
	})
	if err != nil {
		return out
	}
	for i, c := range cmds {
		out[i] = c.Val() > 0
	}
	return out
}

// Close is a no-op; the caller manages the Redis client lifecycle.
func (s *RedisStore) Close() {}
