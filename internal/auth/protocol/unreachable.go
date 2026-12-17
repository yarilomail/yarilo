package protocol

import "errors"

// ErrUnreachable marks a passdb or userdb call that got no answer: the
// connection was refused or reset, DNS or TLS failed, the call timed out, an
// HTTP backend said 5xx or 429, or an SQL server reported its connection
// gone. Only such a failure lets an expired cache entry answer
// (auth_cache_outage_ttl). An answer the backend gave, even one that cannot
// be used (an HTTP 4xx, an unparsable body, a row without a password), is
// not one: a backend may report a disabled account that way, and the cache
// must not keep such an account logging in.
//
// Drivers wrap it with %w at the point where they know which it was.
var ErrUnreachable = errors.New("backend unreachable")

// IsUnreachable reports whether err is a failure to reach the backend.
func IsUnreachable(err error) bool { return errors.Is(err, ErrUnreachable) }

// errOutageMismatch marks a login refused in an outage because its password
// differs from the cached one: the client still gets temp_fail, and the
// penalty counts it as the wrong password it is.
var errOutageMismatch = errors.New("password differs from the cached one")
