package managesieve

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"time"

	authrelay "github.com/yarilomail/yarilo/v2/internal/auth/client"

	"github.com/yarilomail/yarilo/v2/internal/loginproto"
	"github.com/yarilomail/yarilo/v2/internal/sieve"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"
	"github.com/yarilomail/yarilo/v2/pkg/dict"
	"github.com/yarilomail/yarilo/v2/pkg/locks"
	"github.com/yarilomail/yarilo/v2/pkg/mailbox"
)

// Server is the yarilo ManageSieve backend.
type Server struct {
	opts Options
}

// Options configures the ManageSieve backend server.
type Options struct {
	// Locker coordinates cross-process writes to script files.
	Locker locks.Locker
	// DefaultName is the reserved Sieve script name (sieve.default_name). Default: "yarilo".
	DefaultName string
	// Resolver maps usernames to home directories.
	Resolver *mailbox.Resolver
	// Config holds protocol-level tunables.
	Config config.ManageSieveProtocolConfig
	// MaxScriptSize is the script-size limit, which lives in the sieve section
	// (sieve_max_script_size): the managesieve duplicate was folded onto it
	// (#1286), so the server is handed the resolved value rather than reading
	// one of two keys and choosing.
	MaxScriptSize int
	// MaxScripts is sieve_max_num_scripts; 0 lifts the count limit.
	MaxScripts int
	// MaxStorage is sieve_max_storage, a user's script bytes; 0 lifts it.
	MaxStorage int
	// SieveExtensions is what a user's script may use: sieve_extensions less
	// sieve_global_extensions (sieve.UserExtensions).
	SieveExtensions sieve.ExtensionSet
	// MaxRedirects is sieve_max_redirects; 0 refuses a script with redirect.
	MaxRedirects int
	// ScriptsDriver selects the script storage backend: "fs" (default) or "redis".
	ScriptsDriver string
	// ScriptsDict is the dict instance used when ScriptsDriver is "redis".
	ScriptsDict dict.Dict
	// AuthAddr is the host:port of yarilo-auth login protocol used by the
	// PreambleListener to verify session tokens forwarded by the login pod.
	AuthAddr string
	// AuthTLS is the mTLS client config for the yarilo-auth login connection.
	AuthTLS *tls.Config
	// AuthClient sets how the yarilo-auth client waits (auth_client settings).
	AuthClient  authrelay.Options
	PreambleTLS *tls.Config // internal mTLS on the data path (#824)
	// PreambleReadTimeout bounds the read of the preamble (login.preamble_read_timeout).
	PreambleReadTimeout time.Duration
	// MasterAddr is the host:port of yarilo-auth master protocol for userdb lookups.
	MasterAddr string
	// MasterTLS is the mTLS client config for the yarilo-auth master connection.
	MasterTLS *tls.Config
	// MasterClient sets how the master client connects (auth_client settings).
	MasterClient authclient.Settings
	// MasterPool serves the session userdb lookup from a shared connection
	// instead of dialling one per session (#1419).
	MasterPool *authclient.Pool
}

// New creates a ManageSieve server with the given options.
func New(opts Options) *Server {
	return &Server{opts: opts}
}

// ServeManageSieve wraps ln with a PreambleListener (when AuthAddr is set),
// accepts pre-authenticated connections from the ManageSieve login pod,
// and handles RFC 5804 sessions until ctx is cancelled.
func (srv *Server) ServeManageSieve(ctx context.Context, ln net.Listener) error {
	if srv.opts.AuthAddr != "" {
		ln = &loginproto.PreambleListener{
			Listener:        ln,
			AuthAddr:        srv.opts.AuthAddr,
			AuthTLS:         srv.opts.AuthTLS,
			AuthClient:      srv.opts.AuthClient,
			MasterAddr:      srv.opts.MasterAddr,
			MasterTLS:       srv.opts.MasterTLS,
			MasterClient:    srv.opts.MasterClient,
			MasterPool:      srv.opts.MasterPool,
			ExpectedService: "managesieve",
			TLSConfig:       srv.opts.PreambleTLS,
			ReadTimeout:     srv.opts.PreambleReadTimeout,
		}
	}
	// The wrapper is ours: its auth client goes when this returns (#3084).
	defer ln.Close() //nolint:errcheck
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				slog.Error("managesieve: accept", "err", err)
				return err
			}
		}
		go srv.handleConn(ctx, conn)
	}
}

func (srv *Server) handleConn(ctx context.Context, conn net.Conn) {
	pc, ok := conn.(*loginproto.PreambleConn)
	if !ok {
		slog.Error("managesieve: connection without preamble", "addr", conn.RemoteAddr())
		conn.Close()
		return
	}

	username := pc.Username
	userInfo, err := srv.opts.Resolver.UserInfo(username, pc.Home)
	if err != nil {
		slog.Warn("managesieve: session refused", "user", username, "err", err)
		conn.Close()
		return
	}
	// One id for the session, minted here when the proxy carried none, so the
	// two log lines and every lock name the same session (#1672).
	sid := pc.SessionID
	if sid == "" {
		sid = locks.NewID()
	}

	slog.Info("managesieve: session started", "user", username, "session", sid)

	sess := srv.newSession(conn, username, userInfo.Home, sid)
	// A login pod that resumes sessions offered the multiplexed stream: it
	// learns where each reply ends, and that this backend says so.
	if pc.Muxed() {
		sess.useMux(pc)
		if err := pc.Control(fmt.Sprintf("%s %d", loginproto.ControlResumeOK, loginproto.SnapshotVersion)); err != nil {
			conn.Close()
			return
		}
	}
	sess.serve(ctx)
	slog.Info("managesieve: session ended", "sid", sess.sid, "user", username)
}

func (srv *Server) newSession(conn net.Conn, username, homeDir, sid string) *session {
	defaultName := srv.opts.DefaultName
	if defaultName == "" {
		defaultName = sieve.FallbackDefaultName
	}
	return &session{
		conn:              conn,
		r:                 bufio.NewReader(conn),
		w:                 bufio.NewWriter(conn),
		username:          username,
		homeDir:           homeDir,
		store:             sieve.NewScriptStore(srv.opts.ScriptsDriver, defaultName, srv.opts.Locker, srv.opts.ScriptsDict),
		maxSize:           srv.opts.MaxScriptSize,
		maxScripts:        srv.opts.MaxScripts,
		maxStorage:        srv.opts.MaxStorage,
		maxLine:           int64(srv.opts.Config.MaxLineLength),
		allowedExtensions: srv.opts.SieveExtensions,
		maxRedirects:      srv.opts.MaxRedirects,
		sid:               sid,
	}
}
