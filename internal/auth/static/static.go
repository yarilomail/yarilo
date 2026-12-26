// Package static implements a static passdb and userdb: one shared credential
// and a set of templated fields applied to every user. Useful for tests,
// single-mailbox installs, and proxy front-ends where the backend performs the
// real authentication. It matches every username, so in a chain it belongs
// last.
package static

import (
	"fmt"
	"strings"

	"github.com/emersion/go-sasl"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/auth/scheme"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// userdbFieldPrefix marks a template field as userdb-only (same convention as
// the passwd-file extra column).
const userdbFieldPrefix = "userdb_"

// Config is the open-time configuration for a static backend.
type Config struct {
	// Password is the shared credential ({SCHEME} prefix or DefaultScheme).
	// Empty requires Nopassword.
	Password string
	// Nopassword accepts any supplied password - for proxy front-ends where the
	// upstream authenticates. Mutually exclusive with a non-empty Password.
	Nopassword bool
	// DefaultScheme is the assumed scheme when Password carries no {SCHEME}
	// prefix and no crypt(3) marker. Empty defaults to PLAIN.
	DefaultScheme string
	// Fields are templated user fields (%u/%n/%d expanded per lookup).
	// userdb_-prefixed keys populate the userdb; bare keys are forwarded on the
	// passdb path (allow_nets, proxy, ...).
	Fields map[string]string
	// UsernameFilter skips this entry for names it does not accept.
	UsernameFilter protocol.UsernameFilter
	// AllowAllUsers answers a userdb-only lookup for any name; false, the
	// reference's default, first asks the passdbs whether the user exists.
	AllowAllUsers bool
}

// DB is a static passdb + userdb.
type DB struct {
	password      string
	nopassword    bool
	defaultScheme string
	fields        map[string]string
	filter        protocol.UsernameFilter
	allowAll      bool
	// userExists asks the passdb chain; set by SetUserExists once it is built.
	userExists func(username string, v sqlvars.Vars) (bool, error)
	// existsUsesRequest is set when that check reads the request (#2227).
	existsUsesRequest bool
}

// New validates and builds a static backend.
func New(c Config) (*DB, error) {
	if c.Password == "" && !c.Nopassword {
		return nil, fmt.Errorf("auth/static: static_password is empty and nopassword is not set")
	}
	if c.Password != "" && c.Nopassword {
		return nil, fmt.Errorf("auth/static: static_password and nopassword are mutually exclusive")
	}
	return &DB{
		password:      c.Password,
		nopassword:    c.Nopassword,
		defaultScheme: c.DefaultScheme,
		fields:        c.Fields,
		filter:        c.UsernameFilter,
		allowAll:      c.AllowAllUsers,
	}, nil
}

// SetUserExists gives the userdb the passdb chain to check a name against;
// usesRequest says whether that check reads the request's values.
func (db *DB) SetUserExists(f func(username string, v sqlvars.Vars) (bool, error), usesRequest bool) {
	db.userExists, db.existsUsesRequest = f, usesRequest
}

// UsesRequest is true when the passdb check behind a lookup reads the request.
func (db *DB) UsesRequest() bool {
	return !db.allowAll && db.userExists != nil && db.existsUsesRequest
}

// Authenticate implements protocol.Passdb. Static matches every username its
// filter accepts, so a mismatch is a definitive ResultFail.
func (db *DB) Authenticate(req *protocol.Request) (protocol.Result, error) {
	if !db.filter.Accepts(req.Username) {
		return protocol.ResultNext, nil
	}
	if !db.nopassword && !scheme.VerifyWithDefault(db.password, req.Password, db.defaultScheme) {
		return protocol.ResultFail, nil
	}
	req.Fields.Set("user", req.Username)
	for k, v := range db.fields {
		if v == "" || strings.HasPrefix(k, userdbFieldPrefix) {
			continue
		}
		req.Fields.Set(k, mailbox.ExpandVars(v, req.Username))
	}
	return protocol.ResultOK, nil
}

// Lookup implements protocol.Userdb. Static resolves every username, rendering
// the userdb_-prefixed template fields for the given user.
func (db *DB) Lookup(username string) (*protocol.UserInfo, error) {
	return db.LookupFor(username, sqlvars.Vars{})
}

// LookupFor is Lookup with the request's values for the passdb check.
func (db *DB) LookupFor(username string, v sqlvars.Vars) (*protocol.UserInfo, error) {
	if !db.filter.Accepts(username) {
		return nil, nil
	}
	if !db.allowAll && db.userExists != nil {
		found, err := db.userExists(username, v)
		if err != nil || !found {
			return nil, err
		}
	}
	info := &protocol.UserInfo{Username: username}
	for k, v := range db.fields {
		if v == "" {
			continue
		}
		key, ok := strings.CutPrefix(k, userdbFieldPrefix)
		if !ok {
			continue
		}
		if err := protocol.AssignField(info, key, mailbox.ExpandVars(v, username)); err != nil {
			return nil, fmt.Errorf("auth/static: userdb field %q: %w", key, err)
		}
	}
	return info, nil
}

// LookupCredentials reports that the shared credential covers the user.
func (db *DB) LookupCredentials(username string) (bool, error) {
	return db.filter.Accepts(username), nil
}

// LookupSCRAMSha256 satisfies protocol.SCRAMSha256Lookup. When the shared
// credential is a {SCRAM-SHA-256} verifier it is returned for every user;
// otherwise (nil, nil) so the SASL mech fabricates a fake verifier.
func (db *DB) LookupSCRAMSha256(username string) (*sasl.ScramCredentials, error) {
	if !db.filter.Accepts(username) {
		return nil, nil
	}
	return db.scram(scheme.ParseSCRAMSha256Credentials), nil
}

// LookupSCRAMSha1 is the SHA-1 counterpart.
func (db *DB) LookupSCRAMSha1(username string) (*sasl.ScramCredentials, error) {
	if !db.filter.Accepts(username) {
		return nil, nil
	}
	return db.scram(scheme.ParseSCRAMSha1Credentials), nil
}

func (db *DB) scram(parse func(string) (*sasl.ScramCredentials, bool)) *sasl.ScramCredentials {
	if db.password == "" {
		return nil
	}
	creds, ok := parse(db.password)
	if !ok {
		return nil
	}
	return creds
}

// DriverName satisfies protocol.DriverName for passdb metrics.
func (db *DB) DriverName() string { return "static" }

// LookupPassdb satisfies protocol.PassdbLookup: the shared credential's scheme
// and the passdb-side fields rendered for the user.
func (db *DB) LookupPassdb(username string, _ sqlvars.Vars) (*protocol.PassdbAnswer, error) {
	if !db.filter.Accepts(username) {
		return nil, nil
	}
	a := &protocol.PassdbAnswer{Fields: map[string]string{}}
	if !db.nopassword && db.password != "" {
		a.Scheme, _ = scheme.SplitWithDefault(db.password, db.defaultScheme)
	}
	if db.nopassword {
		a.Fields["nopassword"] = "y"
	}
	for k, v := range db.fields {
		if v == "" || strings.HasPrefix(k, userdbFieldPrefix) {
			continue
		}
		a.Fields[k] = mailbox.ExpandVars(v, username)
	}
	return a, nil
}
