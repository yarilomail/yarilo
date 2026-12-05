package protocol

import "strings"

// Mechanisms are the SASL mechanisms yarilo serves, by their protocol names:
// the one list auth.mechanisms is checked against and every surface offers
// from. A -PLUS variant follows its base mechanism and is not listed apart.
var Mechanisms = []string{MechPlain, MechLogin, MechScramSha256, MechScramSha1, MechOAuthBearer, MechXOAuth2}

// BaseMechanism is mech without its channel-binding -PLUS, upper-cased.
func BaseMechanism(mech string) string {
	return strings.TrimSuffix(strings.ToUpper(mech), "-PLUS")
}

// KnownMechanism reports whether name is one of Mechanisms.
func KnownMechanism(name string) bool {
	for _, m := range Mechanisms {
		if m == strings.ToUpper(name) {
			return true
		}
	}
	return false
}

// WithMechanisms limits what the service offers and runs to names, the
// configured auth.mechanisms; nil keeps the derived list. A login with a
// mechanism outside it is refused as unsupported.
func WithMechanisms(names []string) ServerOption {
	return func(s *Server) {
		if names == nil {
			return
		}
		s.mechanisms = append([]string{}, names...)
	}
}

// offers reports whether mech may be used here: always without a configured
// list, else when its base mechanism is listed.
func (s *Server) offers(mech string) bool { return Allowed(s.mechanisms, mech) }

// offered is the handshake's MECH list: what the chain can serve, cut to the
// configured list.
func (s *Server) offered() [][2]string {
	var out [][2]string
	add := func(mech, kind string) {
		if s.offers(mech) {
			out = append(out, [2]string{mech, kind})
		}
	}
	add(MechPlain, "plaintext")
	add(MechLogin, "plaintext")
	// The list a session advertises is this one: a mechanism it cannot relay
	// is one a client would meet only after choosing it (#1733).
	for _, mech := range s.scramMechanisms() {
		add(mech, "active")
	}
	// Announced only with a token validator in the chain.
	if s.oauth2Passdb() != nil {
		add(MechOAuthBearer, "plaintext")
		add(MechXOAuth2, "plaintext")
	}
	return out
}

// Allowed reports whether mech may be offered under the configured list
// names (auth.mechanisms): every mechanism when names is nil, else those
// whose base is listed. Every surface asks this, so one list decides.
func Allowed(names []string, mech string) bool {
	if names == nil {
		return true
	}
	base := BaseMechanism(mech)
	for _, n := range names {
		if strings.ToUpper(n) == base {
			return true
		}
	}
	return false
}
