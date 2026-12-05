package login

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"strconv"
	"strings"

	proxyproto "github.com/pires/go-proxyproto"

	authclient "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/pkg/lineio"
)

// relayDialer hands the proxy the auth-service client. It is the Server's own
// lazily dialled one, so a proxy holds a single connection per process.
type relayDialer func() (*authclient.Client, error)

// relayContext is what a relayed exchange needs from the connection it serves:
// where to reach the service, and the session id the token is issued for.
type relayContext struct {
	dial      relayDialer
	sessionID string
	// noPenalty is a peer trusted to forward addresses, see handleConn.
	noPenalty bool
}

// authOrigin is what the AUTH line says about the client's connection: TLS,
// the server name and hello fingerprint, the ports and the real peer, the
// client's ID when kept, and a trusted peer's exemption from penalties.
// forwardPort is the client port a trusted forwarder named, if any.
func authOrigin(conn net.Conn, clientID string, noPenalty bool, forwardPort string) []authclient.Option {
	var opts []authclient.Option
	raw := conn
	if tc, ok := conn.(*tls.Conn); ok {
		opts = append(opts, authclient.TLS())
		if name := tc.ConnectionState().ServerName; name != "" {
			opts = append(opts, authclient.LocalName(name))
		}
		raw = tc.NetConn()
		if h, ok := helloHashes.Load(raw); ok {
			if hash, ok := h.(string); ok {
				opts = append(opts, authclient.JA3Hash(hash))
			}
		}
	}
	a := authclient.Addresses{LocalPort: port(raw.LocalAddr()), RemotePort: port(raw.RemoteAddr())}
	if p, err := strconv.Atoi(forwardPort); err == nil {
		a.RemotePort = p
	}
	peer := realConn(raw)
	a.RealLocalIP, a.RealLocalPort = hostPort(peer.LocalAddr())
	a.RealRemoteIP, a.RealRemotePort = hostPort(peer.RemoteAddr())
	opts = append(opts, authclient.Conn(a))
	if clientID != "" {
		opts = append(opts, authclient.ClientID(clientID))
	}
	if noPenalty {
		opts = append(opts, authclient.NoPenalty())
	}
	return opts
}

// realConn is the TCP connection itself, under a PROXY header's rewrite.
func realConn(c net.Conn) net.Conn {
	if pc, ok := c.(*proxyproto.Conn); ok {
		return pc.Raw()
	}
	return c
}

func port(a net.Addr) int {
	_, p := hostPort(a)
	return p
}

func hostPort(a net.Addr) (string, int) {
	if a == nil {
		return "", 0
	}
	host, ps, err := net.SplitHostPort(a.String())
	if err != nil {
		return "", 0
	}
	p, _ := strconv.Atoi(ps)
	return host, p
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// relayMechanisms are what the service announced and the proxy relays: SCRAM,
// and OAuth when a token validator is in the chain.
func relayMechanisms(rc relayContext, conn net.Conn) []string {
	dial := rc.dial
	if dial == nil {
		return nil
	}
	cl, err := dial()
	if err != nil {
		return nil
	}
	bound := channelBinding(conn) != nil
	var out []string
	for _, mech := range cl.Mechanisms() {
		if !isRelayMech(mech) {
			continue
		}
		if strings.HasSuffix(mech, "-PLUS") && !bound {
			continue
		}
		out = append(out, mech)
	}
	return out
}

// offersMech reports whether the auth service's handshake offers mech, by
// its base name: auth.mechanisms cuts that list, and the proxy offers and
// accepts nothing beyond it (#2830). The proxy has no list of its own: the
// greeting waits for the handshake (waitForAuthHandshake), and a service
// gone after it answers the login with the usual temporary refusal.
func offersMech(rc relayContext, mech string) bool {
	if rc.dial == nil {
		return false
	}
	cl, err := rc.dial()
	if err != nil {
		return false
	}
	mech = protocol.BaseMechanism(mech)
	for _, m := range cl.Mechanisms() {
		if protocol.BaseMechanism(m) == mech {
			return true
		}
	}
	return false
}

// refusesMech reports whether a login with mech is refused here as
// unsupported: only when the service's handshake is in hand and does not
// offer it. With the service gone after the greeting the login goes on and
// meets the usual temporary refusal; nothing is decided from a list of the
// proxy's own.
func refusesMech(rc relayContext, mech string) bool {
	if rc.dial == nil {
		return true
	}
	cl, err := rc.dial()
	if err != nil {
		return false
	}
	return !offersMech(relayContext{dial: func() (*authclient.Client, error) { return cl, nil }}, mech)
}

// isRelayMech is a mechanism the service runs and the proxy only carries.
func isRelayMech(mech string) bool {
	base := protocol.BaseMechanism(mech)
	return base == protocol.MechScramSha256 || base == protocol.MechScramSha1 ||
		base == protocol.MechOAuthBearer || base == protocol.MechXOAuth2
}

// advertisedRelay is what may be offered now: an OAuth token is a password,
// held back with PLAIN on an open line.
func advertisedRelay(rc relayContext, conn net.Conn, cleartextOK bool) []string {
	var out []string
	for _, mech := range relayMechanisms(rc, conn) {
		if isCleartextMech(mech) && !cleartextOK {
			continue
		}
		out = append(out, mech)
	}
	return out
}

// channelBinding is the RFC 9266 exporter output of the client's TLS
// connection. The proxy terminates TLS, so these bytes exist only here.
func channelBinding(conn net.Conn) []byte {
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return nil
	}
	state := tc.ConnectionState()
	if state.Version < tls.VersionTLS13 {
		return nil
	}
	material, err := state.ExportKeyingMaterial("EXPORTER-Channel-Binding", nil, 32)
	if err != nil {
		return nil
	}
	return material
}

// saslRelayOutcome is what a relayed exchange produced: an authenticated
// identity, or a refusal the caller reports in its own protocol's words.
type saslRelayOutcome struct {
	username string
	result   *authclient.AuthResult
}

// runRelayedSASL drives one exchange. writeChallenge and readResponse are the
// protocol's own spellings of sending and reading the SASL bytes.
func runRelayedSASL(
	rc relayContext,
	conn net.Conn,
	mech, service, clientIP, clientID string,
	initial []byte,
	writeChallenge func([]byte) error,
	readResponse func() ([]byte, error),
) (*saslRelayOutcome, error) {
	if rc.dial == nil {
		return nil, fmt.Errorf("login: no auth relay configured")
	}
	cl, err := rc.dial()
	if err != nil {
		return nil, fmt.Errorf("login: auth relay unavailable: %w", err)
	}
	var cb []byte
	if strings.HasSuffix(mech, "-PLUS") {
		if cb = channelBinding(conn); cb == nil {
			return nil, fmt.Errorf("login: %s needs a channel binding this connection has none of", mech)
		}
	}
	srv := authclient.NewRelayServer(cl, mech, service, clientIP, loginproto.LocalIP(conn), rc.sessionID, cb,
		authOrigin(conn, clientID, rc.noPenalty, "")...)
	// An exchange the client abandons frees the service's half at once, rather
	// than waiting out its deadline there (#1733).
	defer srv.Cancel()

	response := initial
	for {
		challenge, done, nerr := srv.Next(response)
		if nerr != nil {
			return nil, nerr
		}
		if done {
			// RFC 5802 §5: a login whose v= never arrives is one a real client
			// refuses after we accepted it. Deliver it, await the empty ack.
			if len(challenge) > 0 {
				if werr := writeChallenge(challenge); werr != nil {
					return nil, werr
				}
				if _, rerr := readResponse(); rerr != nil {
					return nil, rerr
				}
			}
			return &saslRelayOutcome{username: srv.Result.Username, result: srv.Result}, nil
		}
		if werr := writeChallenge(challenge); werr != nil {
			return nil, werr
		}
		response, err = readResponse()
		if err != nil {
			return nil, err
		}
	}
}

// saslIO is how both IMAP and POP3 spell a challenge and a response: "+ " and
// base64, with "*" for a client that walks away.
func saslIO(conn net.Conn, rd *bufio.Reader) (func([]byte) error, func() ([]byte, error)) {
	write := func(challenge []byte) error {
		_, err := fmt.Fprintf(conn, "+ %s\r\n", base64.StdEncoding.EncodeToString(challenge))
		return err
	}
	read := func() ([]byte, error) {
		line, err := lineio.ReadLine(rd, lineio.MaxClient)
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "*" {
			return nil, fmt.Errorf("login: the client cancelled the exchange")
		}
		return base64.StdEncoding.DecodeString(line)
	}
	return write, read
}

// smtpSASLIO is SMTP's spelling: "334 " and base64, "*" to cancel.
func smtpSASLIO(conn net.Conn, rd *bufio.Reader) (func([]byte) error, func() ([]byte, error)) {
	write := func(challenge []byte) error {
		_, err := fmt.Fprintf(conn, "334 %s\r\n", base64.StdEncoding.EncodeToString(challenge))
		return err
	}
	_, read := saslIO(conn, rd)
	return write, read
}
