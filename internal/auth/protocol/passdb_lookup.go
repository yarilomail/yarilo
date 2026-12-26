package protocol

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/yarilomail/yarilo/v2/pkg/sqlvars"
)

// PassdbAnswer is what a passdb holds for a user, read without a credential.
// Scheme is the stored password's scheme name (SHA512-CRYPT), empty when the
// passdb keeps no password; Fields are the extra fields a login would get.
type PassdbAnswer struct {
	Scheme string
	Fields map[string]string
}

// PassdbLookup is a passdb that can answer for a user without verifying a
// credential. A nil answer and nil error mean the user is unknown here.
type PassdbLookup interface {
	LookupPassdb(username string, v sqlvars.Vars) (*PassdbAnswer, error)
}

// errPassdbLookupUnsupported is the answer when no passdb in the chain can
// look a user up without a credential (a token passdb only verifies).
var errPassdbLookupUnsupported = fmt.Errorf("not supported by this passdb")

// LookupPassdbChain asks each passdb that can look up without a credential;
// the first that knows the user answers. found is false when none does.
func LookupPassdbChain(passdbs []Passdb, username string, v sqlvars.Vars) (*PassdbAnswer, error) {
	asked := false
	for _, db := range passdbs {
		pl, ok := db.(PassdbLookup)
		if !ok {
			continue
		}
		asked = true
		a, err := pl.LookupPassdb(username, v)
		if err != nil {
			return nil, err
		}
		if a != nil {
			return a, nil
		}
	}
	if !asked {
		return nil, errPassdbLookupUnsupported
	}
	return nil, nil
}

// SecretField reports whether a field carries a secret, for an answer that
// must name it without its value.
func SecretField(name string) bool { return secretField(name) }

// secretField reports whether a passdb field carries a secret, so an answer
// names it without its value: the proxy password and any key that says it
// holds a password, secret, token or key.
func secretField(name string) bool {
	n := strings.ToLower(name)
	if n == "pass" {
		return true
	}
	for _, w := range []string{"password", "secret", "token", "key"} {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// handlePass answers `PASS <id> <user> [service=…] [rip=…] [lip=…]` with the
// passdb's fields for the user, as a login would get them, without verifying a
// credential: `PASS <id> <user> password={SCHEME} k=v…`. A secret field is
// sent by name with an empty value. NOTFOUND when no passdb knows the user.
func (s *MasterServer) handlePass(conn net.Conn, fields []string) string {
	if len(fields) < 3 {
		fmt.Fprintf(conn, "FAIL\t%s\treason=PASS requires id + username\n", parseID(fields))
		return "bad_request"
	}
	id, username := fields[1], canonicalUser(s.usernameFormat, fields[2])
	var v sqlvars.Vars
	for _, f := range fields[3:] {
		if x, ok := strings.CutPrefix(f, "service="); ok {
			v.Service = x
		} else if x, ok := strings.CutPrefix(f, "rip="); ok {
			v.RemoteIP = x
		} else if x, ok := strings.CutPrefix(f, "lip="); ok {
			v.LocalIP = x
		}
	}
	a, err := LookupPassdbChain(s.passdbs, username, v)
	if err != nil {
		fmt.Fprintf(conn, "FAIL\t%s\treason=%s\n", id, escapeReason(err.Error()))
		if err == errPassdbLookupUnsupported {
			return "unsupported"
		}
		return "error"
	}
	if a == nil {
		fmt.Fprintf(conn, "NOTFOUND\t%s\n", id)
		return "notfound"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "PASS\t%s\t%s", id, escapeValue(username))
	if a.Scheme != "" {
		fmt.Fprintf(&b, "\tpassword={%s}", escapeValue(a.Scheme))
	}
	keys := make([]string, 0, len(a.Fields))
	for k := range a.Fields {
		if k != "password" && k != "user" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if secretField(k) {
			fmt.Fprintf(&b, "\t%s=", escapeValue(k))
			continue
		}
		fmt.Fprintf(&b, "\t%s=%s", escapeValue(k), escapeValue(a.Fields[k]))
	}
	b.WriteByte('\n')
	_, _ = conn.Write([]byte(b.String()))
	return "ok"
}
