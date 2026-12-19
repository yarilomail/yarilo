package backendapi

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // SCRAM-SHA-1 is a mechanism the auth service offers
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	loginauth "github.com/yarilomail/yarilo/v2/internal/auth/client"
	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/authclient"
)

// LoginAuth is the auth service's client listener, the one a login proxy
// authenticates on. A password test runs there, so it is the login's path.
type LoginAuth interface {
	AuthenticateAs(authzid, authcid, password, service, remoteIP, localIP, sessionID string, opts ...loginauth.Option) (*loginauth.AuthResult, error)
	BeginSASL(mech, service, remoteIP, localIP, sessionID string, cbind, initial []byte, opts ...loginauth.Option) (*loginauth.SASLExchange, *loginauth.SASLStep, error)
	Consume(token string) error
}

// authTestRequest is a login to try. The name is login, not user, so the
// request is not forwarded to the pod that keeps the user's mail: the test is
// the auth service's.
type authTestRequest struct {
	Login      string            `json:"login"`
	Password   string            `json:"password"`
	Mechanism  string            `json:"mechanism"`
	MasterUser string            `json:"master_user"`
	Info       map[string]string `json:"info"`
}

// authTestInfo is what a test passes as a login would: the service and the
// two addresses. Other keys are refused by name.
type authTestInfo struct {
	service, localIP, remoteIP string
}

var authTestMechanisms = []string{"PLAIN", "LOGIN", "SCRAM-SHA-1", "SCRAM-SHA-256"}

func (s *Server) registerAuthTestRoutes() {
	s.mux.Handle("POST /api/backend/auth/test", s.middleware(s.handleAuthTest))
	s.mux.Handle("POST /api/backend/auth/login", s.middleware(s.handleAuthLogin))
	s.mux.Handle("POST /api/backend/auth/lookup", s.middleware(s.handleAuthLookup))
	s.mux.Handle("POST /api/backend/auth/cache/status", s.middleware(s.handleAuthCacheStatus))
}

func parseAuthTestRequest(req *authTestRequest) (authTestInfo, error) {
	var info authTestInfo
	if req.Login == "" {
		return info, errors.New("login required")
	}
	req.Mechanism = strings.ToUpper(req.Mechanism)
	if req.Mechanism == "" {
		req.Mechanism = "PLAIN"
	}
	if !slices.Contains(authTestMechanisms, req.Mechanism) {
		return info, fmt.Errorf("mechanism %q: a password drives only %s", req.Mechanism, strings.Join(authTestMechanisms, ", "))
	}
	if req.MasterUser != "" && req.Mechanism != "PLAIN" {
		return info, errors.New("master_user needs mechanism PLAIN")
	}
	var unknown []string
	for k, v := range req.Info {
		switch k {
		case "service":
			info.service = v
		case "local_ip":
			info.localIP = v
		case "remote_ip":
			info.remoteIP = v
		default:
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return info, fmt.Errorf("info keys %s: only service, local_ip and remote_ip are passed", strings.Join(unknown, ", "))
	}
	if info.service == "" {
		info.service = "imap"
	}
	return info, nil
}

// authTestOutcome is one test's verdict, as the routes answer it.
type authTestOutcome struct {
	Result string      `json:"result"`
	Reason string      `json:"reason,omitempty"`
	User   string      `json:"user,omitempty"`
	Fields [][2]string `json:"fields,omitempty"`
}

// runAuthTest authenticates as a login would on the client listener and
// returns the verdict; a temporary failure or an unreachable service is the
// error. A session token the service issued is retired at once: no session
// follows a test.
func (s *Server) runAuthTest(req authTestRequest, info authTestInfo) (*authTestOutcome, *loginauth.AuthResult, error) {
	var res *loginauth.AuthResult
	var err error
	switch req.Mechanism {
	case "PLAIN":
		authzid, authcid := "", req.Login
		if req.MasterUser != "" {
			authzid, authcid = req.Login, req.MasterUser
		}
		res, err = s.opts.LoginAuth.AuthenticateAs(authzid, authcid, req.Password, info.service, info.remoteIP, info.localIP, "")
	default:
		res, err = s.saslAuthTest(req, info)
	}
	var refused *loginauth.RefusedError
	switch {
	case errors.Is(err, loginauth.ErrAuthFailed):
		return &authTestOutcome{Result: "failed", Reason: "authentication failed"}, nil, nil
	case errors.As(err, &refused):
		return &authTestOutcome{Result: "failed", Reason: refused.Reason}, nil, nil
	case err != nil:
		return nil, nil, err
	}
	if res.Token != "" {
		if cerr := s.opts.LoginAuth.Consume(res.Token); cerr != nil && !errors.Is(cerr, loginauth.ErrTokenGone) {
			slog.Debug("backendapi: auth test token not retired", "login", req.Login, "err", cerr)
		}
	}
	out := &authTestOutcome{Result: "ok", User: res.Username}
	for _, f := range res.Fields {
		if f[0] == "user" {
			continue
		}
		if protocol.SecretField(f[0]) {
			f[1] = ""
		}
		out.Fields = append(out.Fields, f)
	}
	return out, res, nil
}

// saslAuthTest drives LOGIN or SCRAM with the password, as a mail client would.
func (s *Server) saslAuthTest(req authTestRequest, info authTestInfo) (*loginauth.AuthResult, error) {
	var sc *scramClient
	var initial []byte
	switch req.Mechanism {
	case "LOGIN":
		// The auth protocol carries LOGIN as one response, name and
		// password, the way a login proxy sends it after the two prompts.
		initial = []byte(req.Login + "\x00" + req.Password)
	case "SCRAM-SHA-1":
		sc = newScramClient(sha1.New, req.Login, req.Password)
		initial = sc.first()
	case "SCRAM-SHA-256":
		sc = newScramClient(sha256.New, req.Login, req.Password)
		initial = sc.first()
	}
	x, step, err := s.opts.LoginAuth.BeginSASL(req.Mechanism, info.service, info.remoteIP, info.localIP, "", nil, initial)
	if err != nil {
		return nil, err
	}
	for step != nil && !step.Done {
		var resp []byte
		if sc == nil {
			err = errors.New(req.Mechanism + ": the service asked for more than the password")
		} else {
			resp, err = sc.final(step.Challenge)
		}
		if err != nil {
			x.Cancel()
			return nil, err
		}
		if step, err = x.Next(resp); err != nil {
			return nil, err
		}
	}
	if step == nil || step.Result == nil {
		return nil, errors.New("sasl exchange ended without a verdict")
	}
	if sc != nil && len(step.Final) > 0 {
		// The server proves it knew the verifier too.
		if _, err := sc.final(step.Final); err != nil {
			return nil, err
		}
	}
	return step.Result, nil
}

// authTestStatus maps a test's error to its status.
func authTestStatus(err error) int {
	if errors.Is(err, loginauth.ErrTempFail) || errors.Is(err, errLoginUnreachable) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

// errLoginUnreachable is a client listener that could not be dialled, or that
// refused backend-api: during a rollout, an auth pod older than backend-api.
var errLoginUnreachable = errors.New("the auth service's client listener is not reachable")

// lazyLoginAuth dials the client listener on first use and again after a
// failed dial, so backend-api starts without it: a pod of an older auth
// release refuses backend-api there until it is rolled, and the password
// tests answer 503 until then rather than holding backend-api down.
type lazyLoginAuth struct {
	mu   sync.Mutex
	dial func() (*loginauth.Client, error)
	c    *loginauth.Client
}

// NewLazyLoginAuth is a LoginAuth that dials with dial when first used.
func NewLazyLoginAuth(dial func() (*loginauth.Client, error)) *lazyLoginAuth {
	return &lazyLoginAuth{dial: dial}
}

func (l *lazyLoginAuth) client() (*loginauth.Client, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.c != nil {
		return l.c, nil
	}
	c, err := l.dial()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errLoginUnreachable, err)
	}
	l.c = c
	return c, nil
}

// Close closes the client if it was dialled.
func (l *lazyLoginAuth) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.c == nil {
		return nil
	}
	return l.c.Close()
}

func (l *lazyLoginAuth) AuthenticateAs(authzid, authcid, password, service, remoteIP, localIP, sessionID string, opts ...loginauth.Option) (*loginauth.AuthResult, error) {
	c, err := l.client()
	if err != nil {
		return nil, err
	}
	return c.AuthenticateAs(authzid, authcid, password, service, remoteIP, localIP, sessionID, opts...)
}

func (l *lazyLoginAuth) BeginSASL(mech, service, remoteIP, localIP, sessionID string, cbind, initial []byte, opts ...loginauth.Option) (*loginauth.SASLExchange, *loginauth.SASLStep, error) {
	c, err := l.client()
	if err != nil {
		return nil, nil, err
	}
	return c.BeginSASL(mech, service, remoteIP, localIP, sessionID, cbind, initial, opts...)
}

func (l *lazyLoginAuth) Consume(token string) error {
	c, err := l.client()
	if err != nil {
		return err
	}
	return c.Consume(token)
}

// logAuthTest leaves one line per test: who, through which service, from
// which address, and the verdict. Never the password.
func logAuthTest(route string, req authTestRequest, info authTestInfo, result string) {
	slog.Info("backendapi: password test", "route", route, "login", req.Login, "service", info.service,
		"remote_ip", info.remoteIP, "local_ip", info.localIP, "master_user", req.MasterUser,
		"mechanism", req.Mechanism, "result", result)
}

func (s *Server) authTestPrelude(w http.ResponseWriter, r *http.Request) (authTestRequest, authTestInfo, bool) {
	var req authTestRequest
	if !decodeJSON(w, r, &req) {
		return req, authTestInfo{}, false
	}
	info, err := parseAuthTestRequest(&req)
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return req, info, false
	}
	if s.opts.LoginAuth == nil {
		apiError(w, "auth test requires the auth service's client listener (auth_service)", http.StatusServiceUnavailable)
		return req, info, false
	}
	return req, info, true
}

func (s *Server) handleAuthTest(w http.ResponseWriter, r *http.Request) {
	req, info, ok := s.authTestPrelude(w, r)
	if !ok {
		return
	}
	out, _, err := s.runAuthTest(req, info)
	if err != nil {
		logAuthTest("auth/test", req, info, "error")
		apiError(w, err.Error(), authTestStatus(err))
		return
	}
	logAuthTest("auth/test", req, info, out.Result)
	apiJSON(w, out)
}

// authLoginOutcome is a test and the userdb lookup a session makes after it.
type authLoginOutcome struct {
	authTestOutcome
	Userdb map[string]string `json:"userdb,omitempty"`
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	req, info, ok := s.authTestPrelude(w, r)
	if !ok {
		return
	}
	if s.opts.AuthClient == nil {
		apiError(w, "auth login requires backend_api.auth_master_addr", http.StatusServiceUnavailable)
		return
	}
	out, res, err := s.runAuthTest(req, info)
	if err != nil {
		logAuthTest("auth/login", req, info, "error")
		apiError(w, err.Error(), authTestStatus(err))
		return
	}
	logAuthTest("auth/login", req, info, out.Result)
	if out.Result != "ok" {
		apiJSON(w, authLoginOutcome{authTestOutcome: *out})
		return
	}
	name := res.Username
	if name == "" {
		name = req.Login
	}
	ui, err := s.opts.AuthClient.UserdbFor(r.Context(), name, info.service)
	if err != nil {
		apiError(w, "userdb: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	if ui == nil {
		apiError(w, "userdb: no user "+name, http.StatusNotFound)
		return
	}
	ud := map[string]string{}
	ui.VisitFields(func(k, v string) {
		if protocol.SecretField(k) {
			v = ""
		}
		ud[k] = v
	})
	apiJSON(w, authLoginOutcome{authTestOutcome: *out, Userdb: ud})
}

// authLookupRequest asks the passdb for logins without a password. A login
// with `*` or `?` is a mask over the users the userdb lists.
type authLookupRequest struct {
	Logins []string          `json:"logins"`
	Info   map[string]string `json:"info"`
}

type authLookupAnswer struct {
	Login    string      `json:"login"`
	Found    bool        `json:"found"`
	Password string      `json:"password,omitempty"`
	Fields   [][2]string `json:"fields,omitempty"`
	Hidden   []string    `json:"hidden,omitempty"`
	Error    string      `json:"error,omitempty"`
}

func (s *Server) handleAuthLookup(w http.ResponseWriter, r *http.Request) {
	var req authLookupRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Logins) == 0 {
		apiError(w, "logins required", http.StatusBadRequest)
		return
	}
	info, err := parseAuthTestRequest(&authTestRequest{Login: "-", Info: req.Info})
	if err != nil {
		apiError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if s.opts.AuthClient == nil {
		apiError(w, "auth lookup requires backend_api.auth_master_addr", http.StatusServiceUnavailable)
		return
	}
	names, err := s.expandLoginMasks(r, req.Logins)
	if err != nil {
		apiError(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	out := make([]authLookupAnswer, 0, len(names))
	for _, name := range names {
		a, err := s.opts.AuthClient.PassdbLookup(r.Context(), name, info.service, info.remoteIP, info.localIP)
		if errors.Is(err, authclient.ErrPassdbLookupUnsupported) {
			apiError(w, err.Error(), http.StatusNotImplemented)
			return
		}
		if errors.Is(err, authclient.ErrOlderService) {
			apiError(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		ans := authLookupAnswer{Login: name}
		switch {
		case err != nil:
			ans.Error = err.Error()
		case a != nil:
			ans.Found, ans.Password = true, a.Password
			for _, f := range a.Fields {
				if f.Hidden {
					ans.Hidden = append(ans.Hidden, f.Key)
					continue
				}
				ans.Fields = append(ans.Fields, [2]string{f.Key, f.Value})
			}
		}
		out = append(out, ans)
	}
	if len(out) == 1 && !out[0].Found && out[0].Error == "" && !hasMask(req.Logins[0]) {
		apiError(w, "no passdb knows "+out[0].Login, http.StatusNotFound)
		return
	}
	apiJSON(w, out)
}

func hasMask(name string) bool { return strings.ContainsAny(name, "*?") }

// expandLoginMasks replaces each mask with the users the userdb lists that
// match it, in the userdb's order; a plain name stays as given. A userdb that
// cannot list is the error.
func (s *Server) expandLoginMasks(r *http.Request, logins []string) ([]string, error) {
	var users []string
	listed := false
	var out []string
	for _, l := range logins {
		if !hasMask(l) {
			out = append(out, l)
			continue
		}
		if !listed {
			u, err := s.opts.AuthClient.IterateUsers(r.Context())
			if err != nil {
				return nil, fmt.Errorf("mask %q: the userdb cannot list its users: %w", l, err)
			}
			users, listed = u, true
		}
		for _, u := range users {
			if protocol.UserMaskMatch(l, u) {
				out = append(out, u)
			}
		}
	}
	return out, nil
}

type authCacheStatusRequest struct {
	Reset bool `json:"reset"`
}

type authCacheStatusResponse struct {
	Pod             string `json:"pod"`
	EntriesShared   bool   `json:"entries_shared"`
	Hits            uint64 `json:"hits"`
	Misses          uint64 `json:"misses"`
	HitRatioPercent uint64 `json:"hit_ratio_percent"`
	PosEntries      int64  `json:"pos_entries"`
	NegEntries      int64  `json:"neg_entries"`
	PosSize         int64  `json:"pos_size"`
	NegSize         int64  `json:"neg_size"`
	UsedSize        int64  `json:"used_size"`
	MaxSize         int64  `json:"max_size"`
}

func (s *Server) handleAuthCacheStatus(w http.ResponseWriter, r *http.Request) {
	var req authCacheStatusRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &req) {
		return
	}
	if s.opts.AuthClient == nil {
		apiError(w, "auth cache status requires backend_api.auth_master_addr", http.StatusServiceUnavailable)
		return
	}
	st, err := s.opts.AuthClient.CacheStatus(r.Context(), req.Reset)
	if errors.Is(err, authclient.ErrOlderService) {
		apiError(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		apiError(w, err.Error(), http.StatusBadGateway)
		return
	}
	out := authCacheStatusResponse{Pod: st.Pod, EntriesShared: st.EntriesShared, Hits: st.Hits, Misses: st.Misses,
		PosEntries: st.PosEntries, NegEntries: st.NegEntries, PosSize: st.PosSize,
		NegSize: st.NegSize, UsedSize: st.UsedSize, MaxSize: st.MaxSize}
	if total := st.Hits + st.Misses; total > 0 {
		out.HitRatioPercent = st.Hits * 100 / total
	}
	apiJSON(w, out)
}

// scramClient is the client side of SCRAM without channel binding, enough to
// drive a password test through the auth service.
type scramClient struct {
	newHash          func() hash.Hash
	user, password   string
	nonce, firstBare string
	serverSignature  []byte
}

func newScramClient(h func() hash.Hash, user, password string) *scramClient {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return &scramClient{newHash: h, user: user, password: password, nonce: base64.RawStdEncoding.EncodeToString(b)}
}

func scramName(s string) string {
	return strings.NewReplacer("=", "=3D", ",", "=2C").Replace(s)
}

func (c *scramClient) first() []byte {
	c.firstBare = "n=" + scramName(c.user) + ",r=" + c.nonce
	return []byte("n,," + c.firstBare)
}

// final answers server-first; a second challenge (server-final) is checked.
func (c *scramClient) final(challenge []byte) ([]byte, error) {
	if c.serverSignature != nil {
		v, ok := strings.CutPrefix(string(challenge), "v=")
		got, err := base64.StdEncoding.DecodeString(v)
		if !ok || err != nil || !hmac.Equal(got, c.serverSignature) {
			return nil, errors.New("SCRAM: the server's signature does not match")
		}
		return nil, nil
	}
	attrs := map[string]string{}
	for _, p := range strings.Split(string(challenge), ",") {
		if k, v, ok := strings.Cut(p, "="); ok {
			attrs[k] = v
		}
	}
	nonce, saltB64, iterS := attrs["r"], attrs["s"], attrs["i"]
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil || !strings.HasPrefix(nonce, c.nonce) {
		return nil, errors.New("SCRAM: malformed server-first")
	}
	iter, err := strconv.Atoi(iterS)
	if err != nil || iter <= 0 {
		return nil, errors.New("SCRAM: malformed iteration count")
	}
	salted, err := pbkdf2.Key(c.newHash, c.password, salt, iter, c.newHash().Size())
	if err != nil {
		return nil, err
	}
	mac := func(key []byte, msg string) []byte {
		m := hmac.New(c.newHash, key)
		m.Write([]byte(msg))
		return m.Sum(nil)
	}
	clientKey := mac(salted, "Client Key")
	h := c.newHash()
	h.Write(clientKey)
	storedKey := h.Sum(nil)
	withoutProof := "c=biws,r=" + nonce
	authMsg := c.firstBare + "," + string(challenge) + "," + withoutProof
	sig := mac(storedKey, authMsg)
	proof := make([]byte, len(clientKey))
	for i := range clientKey {
		proof[i] = clientKey[i] ^ sig[i]
	}
	c.serverSignature = mac(mac(salted, "Server Key"), authMsg)
	return []byte(withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof)), nil
}
