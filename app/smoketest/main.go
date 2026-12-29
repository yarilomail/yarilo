// smoketest verifies a live yarilo deployment: exit 0 when every check passed,
// 1 otherwise. IMAP conformance belongs to imaptest, not here.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	flagHost = flag.String("host", "localhost", "yarilo hostname; the default for every per-protocol host below")
	// One address does not serve every protocol: lmtp-login answers only on its
	// ClusterIP, so a single -host left a row unreachable (#1311).
	flagPOP3Host        = flag.String("pop3-host", "", "hostname serving POP3S; defaults to -host")
	flagManageSieveHost = flag.String("managesieve-host", "", "hostname serving ManageSieve; defaults to -host")
	flagLMTPLoginHost   = flag.String("lmtp-login-host", "", "hostname serving lmtp-login; defaults to -host")
	flagIMAPHost        = flag.String("imap-host", "", "IMAP hostname for sieve verify step (defaults to -host)")
	flagSMTPHost        = flag.String("smtp-host", "", "SMTP hostname for sieve mail injection (defaults to -host)")
	flagIMAPSPort       = flag.String("imap-port", "993", "IMAPS port (used by sieve verify step)")
	flagPOP3SPort       = flag.String("pop3s-port", "995", "POP3S port")
	flagSMTPMXPort      = flag.String("smtp-mx-port", "25", "SMTP MX port")
	flagSMTPMXHost      = flag.String("smtp-mx-host", "", "hostname of the inbound MX (defaults to -smtp-host, then -host)")
	flagProxyPort       = flag.String("proxy-protocol-port", "", "MX port that requires a PROXY header (defaults to -smtp-mx-port)")
	flagXClientPort     = flag.String("xclient-port", "", "MX port that offers XCLIENT (defaults to -smtp-mx-port)")
	flagSMTPSubPort     = flag.String("smtp-sub-port", "587", "SMTP submission port")
	flagLMTPLoginPort   = flag.String("lmtp-login-port", "24", "yarilo-lmtp-login port")
	flagManageSievePort = flag.String("managesieve-port", "4190", "ManageSieve port")
	flagManageSieveUser = flag.String("managesieve-user", "", "ManageSieve PLAIN auth username")
	flagManageSievePass = flag.String("managesieve-pass", "", "ManageSieve PLAIN auth password")
	flagTelemetry       = flag.String("telemetry", "http://localhost:8080", "telemetry base URL")
	flagTimeout         = flag.Duration("timeout", 10*time.Second, "per-check timeout")
	// FTS catch-up can wait up to fts_timeout (30s) under index lag; the read
	// deadline must exceed that budget or a legitimate wait reads as i/o timeout.
	flagIMAPReadTimeout    = flag.Duration("imap-read-timeout", 45*time.Second, "IMAP read deadline for the sieve verify/search steps (must exceed the server fts catch-up budget)")
	flagInsecure           = flag.Bool("insecure", false, "skip TLS certificate verification")
	flagTLSServerName      = flag.String("tls-server-name", "", "name client-facing certificates are verified against, when dialled by service name or IP")
	flagInternalServerName = flag.String("internal-server-name", "", "pinned internal name the admin APIs' certificates are verified against (internal_tls.server_name)")
	flagSMTPMX             = flag.Bool("smtp-mx", false, "check SMTP MX EHLO (port -smtp-mx-port)")
	flagSMTPSub            = flag.Bool("smtp-sub", false, "check SMTP submission EHLO+STARTTLS, then AUTH and a transaction as -imap-user (port -smtp-sub-port)")
	flagSMTPSubSend        = flag.Bool("smtp-sub-send", false, "send one message through submission and its relay, and find it in -imap-user's INBOX")
	flagProxyProtocol      = flag.Bool("proxy-protocol", false, "send HAProxy PROXY header before SMTP banner")
	flagXClient            = flag.Bool("xclient", false, "check that MX port advertises XCLIENT in EHLO")
	flagAliasRcpt          = flag.String("alias-rcpt", "", "an alias address: one message to it through the PROXY port of the MX must reach the mailbox -alias-user")
	flagAliasUser          = flag.String("alias-user", "", "the mailbox -alias-rcpt delivers to, as an IMAP login")
	flagAliasPass          = flag.String("alias-pass", "", "password of -alias-user")
	flagPOP3S              = flag.Bool("pop3s", false, "check POP3S greeting and CAPA")
	flagPOP3TLS            = flag.String("pop3-tls", "ssl", "POP3 connection: ssl, starttls or none")
	flagPOP3Port           = flag.String("pop3-port", "", "POP3 port; empty falls back to -pop3s-port")
	flagIMAPUser           = flag.String("imap-user", "", "IMAP username used where a check names no identity of its own")
	flagIMAPPass           = flag.String("imap-pass", "", "password for -imap-user")
	flagManageSieveTLS     = flag.String("managesieve-tls", "starttls", "ManageSieve connection: ssl, starttls or none")
	flagIMAPTLS            = flag.String("imap-tls", "ssl", "IMAP connection: ssl, starttls or none")
	flagPOP3User           = flag.String("pop3-user", "", "POP3 username for the maildrop cycle (enables it)")
	flagPOP3Pass           = flag.String("pop3-pass", "", "password for -pop3-user")
	flagLMTPLogin          = flag.Bool("lmtp-login", false, "check yarilo-lmtp-login LHLO greeting (port -lmtp-login-port)")
	flagManageSieve        = flag.Bool("managesieve", false, "check ManageSieve auth + script CRUD (port -managesieve-port)")
	flagSieve              = flag.Bool("sieve", false, "check Sieve plugin execution via SMTP injection + IMAP verify")
	// Named for its role, not for the check that used it first: sieve and FTS
	// both inject a message, which is one role (#1202).
	flagDeliveryHost = flag.String("delivery-host", "", "host that accepts the injected mail (defaults to -smtp-host, then -host)")
	flagDeliveryPort = flag.String("delivery-port", "25", "port that accepts the injected mail")
	// Declared, not inferred from the port: a site running LMTP elsewhere would
	// get the wrong greeting and an error pointing somewhere else.
	flagDeliveryProto = flag.String("delivery-proto", "smtp", `protocol the delivery endpoint speaks: "smtp" (EHLO) or "lmtp" (LHLO)`)

	flagJMAP         = flag.Bool("jmap", false, "check the JMAP session resource (GET /.well-known/jmap)")
	flagJMAPHost     = flag.String("jmap-host", "", "JMAP hostname (defaults to -host)")
	flagJMAPPort     = flag.String("jmap-port", "8443", "JMAP HTTPS port")
	flagJMAPUser     = flag.String("jmap-user", "", "JMAP Basic auth username")
	flagJMAPPass     = flag.String("jmap-pass", "", "password for -jmap-user")
	flagJMAPPushPoll = flag.Int("jmap-push-poll", 60,
		"protocol.jmap.jmap_push_poll of the deployment; the push row waits two of them")
	flagJMAPMaxRequest = flag.Int("jmap-max-size-request", 10485760,
		"protocol.jmap.jmap_max_size_request of the deployment; the body-cap check sends one byte more")
	flagJMAPConnLimit = flag.Int("jmap-conn-limit", 0,
		"the JMAP connection limit per user and address of the deployment, for -jmap-user; enables the 429 row")

	flagPasswdFileUser = flag.String("passwd-file-user", "", "IMAP username backed by the passwd-file passdb (enables the check)")
	flagPasswdFilePass = flag.String("passwd-file-pass", "", "password for -passwd-file-user")
	flagStaticUser     = flag.String("static-user", "", "IMAP username backed by the static passdb (enables the check)")
	flagStaticPass     = flag.String("static-pass", "", "password for -static-user")
	flagWelcomeUser    = flag.String("welcome-user", "", "a user the userdb knows and no run has made a mailbox for; the welcome check makes it and welcomes it (needs -backend-api)")
	flagWelcomePass    = flag.String("welcome-pass", "", "password for -welcome-user")

	flagQuotaUser     = flag.String("quota-user", "", "IMAP username for the QUOTA extension check (enables it)")
	flagQuotaPass     = flag.String("quota-pass", "", "password for -quota-user")
	flagSCRAMUser     = flag.String("scram-user", "", "IMAP username whose passdb entry carries a SCRAM-SHA-256 verifier (enables the SCRAM checks)")
	flagSCRAMPass     = flag.String("scram-pass", "", "password for -scram-user")
	flagQuotaOverUser = flag.String("quota-over-user", "", "IMAP username provisioned over quota, for the enforcement check (enables it)")
	flagQuotaOverPass = flag.String("quota-over-pass", "", "password for -quota-over-user")
	flagACLUser       = flag.String("acl-user", "", "IMAP username for the ACL extension check (enables it)")
	flagACLPass       = flag.String("acl-pass", "", "password for -acl-user")
	// The shared-namespace disclosure matrix (#1085) needs a second account and
	// a namespace both can name. Enabled only when all three are set.
	flagACLPeerUser     = flag.String("acl-peer-user", "", "second IMAP username for the shared-namespace ACL check")
	flagACLPeerPass     = flag.String("acl-peer-pass", "", "password for -acl-peer-user")
	flagACLSharedPrefix = flag.String("acl-shared-prefix", "", `shared namespace prefix for the ACL check, e.g. "Public/"`)

	flagEnvelopeUser = flag.String("envelope-user", "", "IMAP username whose EXISTING INBOX is probed with FETCH (ENVELOPE BODYSTRUCTURE) (enables it)")
	flagEnvelopePass = flag.String("envelope-pass", "", "password for -envelope-user")

	// A deployment that wants the whole gate says so once, instead of
	// diffing the skipped list by hand on every rollout (#1197).
	flagOnly = flag.String("only", "",
		"run only these areas, comma-separated (e.g. \"pop3\" or \"imap,jmap\"); empty runs every area")
	flagRequireAll       = flag.Bool("require-all", false, "treat a check disabled by a missing flag as a failure")
	flagOAuth2TokenURL   = flag.String("oauth2-token-url", "", "IdP token endpoint; enables the oauth2 rows, which log in as -imap-user with a password-grant token")
	flagOAuth2ClientID   = flag.String("oauth2-client-id", "yarilo-test", "public client the password grant is made for")
	flagOAuth2CA         = flag.String("oauth2-ca", "", "PEM CAs the token endpoint is verified against; empty uses the system roots")
	flagRequireAllExcept = flag.String("require-all-except", "",
		"comma-separated check areas -require-all does not demand (e.g. jmap), for deployments that do not run them")

	// The row fails a login on purpose, which leaves a penalty on the run's
	// address: a deployment runs it where no later row logs in from there.
	flagWardenUnblock = flag.Bool("warden-unblock", false, "run the warden unblock row: one failed JMAP login as -jmap-user, its penalty cleared through -backend-api")

	flagFTSUser = flag.String("fts-user", "", "IMAP username for the full-text search check (enables it)")
	flagFTSPass = flag.String("fts-pass", "", "password for -fts-user")
	// One entry per storage driver: the index lives per user, but what the
	// drivers do with a copy differs, so each type carries its own row.
	flagFTSCopyUsers = flag.String("fts-copy-users", "",
		"comma-separated user:pass list for the FTS copy-scope check, one per storage type (defaults to -fts-user); an entry without :pass takes the -password-env password")

	flagDirectorAPI      = flag.String("director-api", "", "director admin API base URL, e.g. http://yarilo-director-api:9103 (enables the check, #755)")
	flagDirectorAPIToken = flag.String("director-api-token", "", "director admin API bearer token (defaults to env DIRECTOR_API_TOKEN / YARILO_ADMIN_TOKEN)")
	// The in-cluster address is yarilo-backend itself, and 9105 speaks mutual
	// TLS, so a bearer token alone cannot reach it (#1280).
	flagBackendAPI      = flag.String("backend-api", "", "backend admin API base URL, e.g. https://yarilo-backend:9105 (enables the quota consistency row, #1209)")
	flagBackendAPIToken = flag.String("backend-api-token", "", "backend admin API bearer token (defaults to env BACKEND_API_TOKEN / YARILO_ADMIN_TOKEN)")
	flagBackendAPICert  = flag.String("backend-api-cert", "", "client certificate for an mTLS backend admin API (PEM); needs -backend-api-key")
	flagBackendAPIKey   = flag.String("backend-api-key", "", "private key for -backend-api-cert (PEM)")
	flagBackendAPICA    = flag.String("backend-api-ca", "", "CA bundle that signs the backend admin API certificate (PEM); unset trusts the system roots, or none with -insecure")
)

// check is one gate item. A skip keeps it in the list, naming the flag that
// would enable it, so the summary describes the intended gate (#1197).
type check struct {
	area string
	name string
	fn   func() error
	skip string
}

// unmeasurableError is a check saying the deployment cannot answer its
// question, as opposed to answering it wrongly. Treated as a skip.
type unmeasurableError struct{ reason string }

func (e unmeasurableError) Error() string { return "cannot be measured here: " + e.reason }

func unmeasurable(format string, args ...any) error {
	return unmeasurableError{reason: fmt.Sprintf(format, args...)}
}

// summary is the reported gate. Returned rather than only logged so the
// counts are assertable.
type summary struct {
	total, passed, failed, skipped int
	// exempt counts the skips forgiven by -require-all-except; they are part
	// of skipped, not a separate bucket.
	exempt int
}

type result struct {
	name string
	err  error
}

// pop3Host and its siblings fall back to -host, so a deployment answering on
// one address needs no extra flags.
func pop3Host() string {
	if *flagPOP3Host != "" {
		return *flagPOP3Host
	}
	return *flagHost
}

func manageSieveHost() string {
	if *flagManageSieveHost != "" {
		return *flagManageSieveHost
	}
	return *flagHost
}

func lmtpLoginHost() string {
	if *flagLMTPLoginHost != "" {
		return *flagLMTPLoginHost
	}
	return *flagHost
}

func imapHost() string {
	if *flagIMAPHost != "" {
		return *flagIMAPHost
	}
	return *flagHost
}

// deliveryHost resolves the injection endpoint, preferring its own flag and
// falling back to what the checks used before it existed.
func deliveryHost() string {
	if *flagDeliveryHost != "" {
		return *flagDeliveryHost
	}
	return smtpHost()
}

// mxHost is the inbound listener, which is a different host from submission
// whenever the MX runs outside this release's namespace.
func mxHost() string {
	if *flagSMTPMXHost != "" {
		return *flagSMTPMXHost
	}
	return smtpHost()
}

func smtpHost() string {
	if *flagSMTPHost != "" {
		return *flagSMTPHost
	}
	return *flagHost
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	flag.Parse()
	if err := applyPasswordEnv(flag.CommandLine, os.LookupEnv); err != nil {
		fmt.Fprintln(os.Stderr, "smoketest:", err)
		os.Exit(2)
	}

	if ran, err := runMailtrap(); ran {
		if err != nil {
			fmt.Fprintln(os.Stderr, "mailtrap:", err)
			os.Exit(1)
		}
		return
	}
	if *flagPushListen != "" {
		if err := runPushListen(); err != nil && !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "push-listen:", err)
			os.Exit(1)
		}
		return
	}
	if err := validateDeliveryProto(*flagDeliveryProto); err != nil {
		slog.Error("smoke: bad -delivery-proto", "err", err)
		os.Exit(2)
	}
	checks := register()
	checks, err := keepAreas(checks, *flagOnly)
	if err != nil {
		slog.Error("smoke: bad -only", "err", err)
		os.Exit(2)
	}
	exempt, err := parseExemptions(*flagRequireAllExcept, *flagRequireAll, checks)
	if err != nil {
		slog.Error("smoke: bad -require-all-except", "err", err)
		os.Exit(2)
	}
	if s := runChecks(checks, *flagRequireAll, exempt, os.Stderr); s.failed > 0 {
		os.Exit(1)
	}
}

// validateDeliveryProto refuses an unknown protocol rather than falling back
// to EHLO, which is the mismatch this flag exists to prevent (#1202).
func validateDeliveryProto(proto string) error {
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "smtp", "lmtp":
		return nil
	default:
		return fmt.Errorf("-delivery-proto %q is neither smtp nor lmtp", proto)
	}
}

// register lists the whole gate, enabled or not: a summary counting only what
// ran keeps saying green with fewer checks than last time (#1197).
func register() []check {
	var checks []check
	want := func(area string, enabled bool, name, needs string, fn func() error) {
		if enabled {
			checks = append(checks, check{area: area, name: name, fn: fn})
			return
		}
		checks = append(checks, check{area: area, name: name, skip: needs})
	}

	telemetry := *flagTelemetry != ""
	want("telemetry", telemetry, "telemetry /healthz", "needs -telemetry", checkHealth)
	want("telemetry", telemetry, "telemetry /readyz", "needs -telemetry", checkReady)
	want("smtp", *flagSMTPMX, "smtp MX EHLO", "needs -smtp-mx", checkSMTPMX)
	want("smtp", *flagSMTPSub, "smtp submission EHLO+STARTTLS", "needs -smtp-sub", checkSMTPSubmission)
	want("smtp", *flagSMTPSubSend && *flagIMAPUser != "", "smtp submission sends through the relay to a mailbox",
		"needs -smtp-sub-send and -imap-user", checkSMTPSubmissionSend)
	want("smtp", *flagProxyProtocol, "smtp MX PROXY protocol", "needs -proxy-protocol", checkSMTPProxyProtocol)
	want("smtp", *flagXClient, "smtp MX XCLIENT cap", "needs -xclient", checkSMTPXClient)
	want("smtp", *flagProxyProtocol && *flagAliasRcpt != "" && *flagAliasUser != "", "smtp MX a message to an alias reaches its mailbox",
		"needs -proxy-protocol, -alias-rcpt and -alias-user", checkSMTPMXAlias)
	want("pop3s", *flagPOP3S, "pop3s CAPA", "needs -pop3s", checkPOP3S)
	want("pop3", *flagPOP3User != "", "pop3 maildrop cycle (STAT/LIST/RETR/UIDL/DELE)",
		"needs -pop3-user", func() error {
			return checkPOP3Cycle(*flagPOP3User, *flagPOP3Pass)
		})
	want("lmtp-login", *flagLMTPLogin, "lmtp-login LHLO", "needs -lmtp-login", checkLMTPLogin)
	want("managesieve", *flagManageSieve, "managesieve auth+CRUD", "needs -managesieve", checkManageSieve)
	want("managesieve", *flagManageSieve && *flagManageSieveUser != "" && *flagBackendAPI != "", sieveAdminCheck,
		"needs -managesieve, -managesieve-user and -backend-api", func() error {
			return checkSieveAdmin(*flagManageSieveUser)
		})
	want("sieve", *flagSieve, "sieve plugins", "needs -sieve", checkSieve)
	want("imap", *flagIMAPUser != "", "imap login", "needs -imap-user", func() error {
		return checkIMAPLogin(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "", "imap EXAMINE is read-only (STORE, EXPUNGE refused; CLOSE expunges nothing)", "needs -imap-user", func() error {
		return checkExamineReadOnly(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "", "imap login with the name in capitals reaches the same mailbox", "needs -imap-user", func() error {
		return checkIMAPLoginCase(*flagIMAPUser, *flagIMAPPass)
	})
	oauth := *flagOAuth2TokenURL != "" && *flagIMAPUser != ""
	const oauthNeeds = "needs -oauth2-token-url and -imap-user"
	want("oauth2", oauth, oauth2IMAPCheck, oauthNeeds, checkOAuth2IMAP)
	want("oauth2", oauth, oauth2POP3Check, oauthNeeds, checkOAuth2POP3)
	want("oauth2", oauth, oauth2SubmissionCheck, oauthNeeds, checkOAuth2Submission)
	want("imap", *flagPasswdFileUser != "", "imap login (passwd-file passdb)", "needs -passwd-file-user", func() error {
		return checkIMAPLogin(*flagPasswdFileUser, *flagPasswdFilePass)
	})
	want("imap", *flagStaticUser != "", "imap login (static passdb)", "needs -static-user", func() error {
		return checkIMAPLogin(*flagStaticUser, *flagStaticPass)
	})
	want("imap", *flagWelcomeUser != "" && *flagBackendAPI != "", welcomeCheck, "needs -welcome-user and -backend-api", func() error {
		return checkWelcome(*flagWelcomeUser, *flagWelcomePass)
	})
	want("imap", *flagIMAPUser != "" && *flagBackendAPI != "", messageSearchCheck, "needs -imap-user and -backend-api", func() error {
		return checkMessageSearch(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "" && *flagBackendAPI != "", messageExpungeCheck, "needs -imap-user and -backend-api", func() error {
		return checkMessageExpunge(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "" && *flagBackendAPI != "", messageCopyMoveCheck, "needs -imap-user and -backend-api", func() error {
		return checkMessageCopyMove(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "" && *flagBackendAPI != "", messageFlagsCheck, "needs -imap-user and -backend-api", func() error {
		return checkMessageFlags(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "" && *flagBackendAPI != "", messageDeduplicateCheck, "needs -imap-user and -backend-api", func() error {
		return checkMessageDeduplicate(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "", autoexpungeCheck, "needs -imap-user", func() error {
		return checkAutoexpunge(*flagIMAPUser, *flagIMAPPass)
	})
	want("imap", *flagIMAPUser != "" && *flagBackendAPI != "", authTestCheck, "needs -imap-user and -backend-api", func() error {
		return checkAuthTest(*flagIMAPUser, *flagIMAPPass)
	})
	want("warden", *flagWardenUnblock && *flagJMAPUser != "" && *flagBackendAPI != "", wardenUnblockCheck,
		"needs -warden-unblock, -jmap-user and -backend-api", func() error {
			return checkWardenUnblock(*flagJMAPUser, *flagJMAPPass)
		})
	want("imap", *flagQuotaUser != "", "imap QUOTA (GETQUOTA)", "needs -quota-user", func() error {
		return checkQuota(*flagQuotaUser, *flagQuotaPass)
	})
	want("imap", *flagSCRAMUser != "", "imap SCRAM-SHA-256 through the login proxy", "needs -scram-user", func() error {
		return checkSCRAMThroughProxy(*flagSCRAMUser, *flagSCRAMPass, false)
	})
	want("imap", *flagSCRAMUser != "", "imap SCRAM-SHA-256-PLUS through the login proxy", "needs -scram-user", func() error {
		return checkSCRAMThroughProxy(*flagSCRAMUser, *flagSCRAMPass, true)
	})
	want("imap", *flagQuotaOverUser != "", "imap QUOTA enforcement (OVERQUOTA)", "needs -quota-over-user", func() error {
		return checkQuotaOver(*flagQuotaOverUser, *flagQuotaOverPass)
	})
	want("imap", *flagACLUser != "", "imap ACL (MYRIGHTS + SETACL round-trip)", "needs -acl-user", func() error {
		return checkACL(*flagACLUser, *flagACLPass)
	})
	want("imap", *flagACLUser != "" && *flagACLPeerUser != "" && *flagACLSharedPrefix != "", "imap ACL disclosure (shared namespace, peer vs absent mailbox)",
		"needs -acl-user, -acl-peer-user and -acl-shared-prefix", func() error {
			return checkACLDisclosure(*flagACLUser, *flagACLPass,
				*flagACLPeerUser, *flagACLPeerPass, *flagACLSharedPrefix)
		})
	want("imap", *flagEnvelopeUser != "", "imap FETCH (ENVELOPE BODYSTRUCTURE) on an existing INBOX",
		"needs -envelope-user", func() error {
			return checkFetchEnvelope(*flagEnvelopeUser, *flagEnvelopePass)
		})
	want("imap", *flagFTSUser != "", "imap FTS (SEARCH BODY/TEXT/HEADER/FROM)", "needs -fts-user", func() error {
		return checkFTS(*flagFTSUser, *flagFTSPass)
	})
	for _, acct := range ftsCopyAccounts() {
		user, pass := acct.user, acct.pass
		withJMAP := *flagJMAP && user == *flagJMAPUser
		// The row reads the index through the admin API (#2456).
		want("imap", user != "" && *flagBackendAPI != "", "imap FTS document is the message ("+user+")",
			"needs -fts-user or -fts-copy-users, and -backend-api", func() error {
				return checkFTSDocumentIsMessage(user, pass, withJMAP)
			})
	}
	// A missing credential is an unchecked surface, not a failure: a red gate
	// for an absent token reads as a broken deployment (#1311).
	want("director", *flagDirectorAPI != "" && directorAPIToken() != "",
		"director admin API status (authenticated)",
		directorRowNeeds(), checkDirectorAPI)

	registerConsistency(&checks)

	jmap := *flagJMAP
	want("jmap", jmap, "jmap endpoint refuses anonymous access", "needs -jmap", checkJMAPUnauthenticated)
	want("jmap", jmap, "jmap session resource (/.well-known/jmap)", "needs -jmap", checkJMAPSession)
	want("jmap", jmap, "jmap batch + back-reference (Core/echo x2)", "needs -jmap", checkJMAPBatch)
	want("jmap", jmap, "jmap body cap refused at the login edge", "needs -jmap", checkJMAPBodyCap)
	want("jmap", jmap && *flagJMAPUser != "" && *flagJMAPConnLimit > 0, "jmap connection limit refused with 429 and Retry-After",
		"needs -jmap, -jmap-user and -jmap-conn-limit", checkJMAPConnLimit)
	want("jmap", jmap, "jmap Mailbox/get (roles, ids, parent tree)", "needs -jmap", checkJMAPMailboxes)
	want("jmap", jmap, "jmap Mailbox/query + back-referenced get", "needs -jmap", checkJMAPMailboxQuery)
	want("jmap", jmap, "jmap Email/query -> Email/get -> download", "needs -jmap", checkJMAPEmailDiscovery)
	want("jmap", jmap, "jmap round trip through a client library (upload, import, read, move, destroy)", "needs -jmap", checkJMAPRoundTrip)
	want("jmap", jmap && *flagSMTPSubSend, "jmap EmailSubmission sends a draft through the relay, without its Bcc",
		"needs -jmap and -smtp-sub-send (a relay)", checkJMAPSubmission)
	want("jmap", jmap && *flagSMTPSubSend, "jmap Email/set with a header:* property, sent through the relay",
		"needs -jmap and -smtp-sub-send (a relay)", checkJMAPCreateAndSend)
	want("jmap", jmap && *flagSMTPSubSend, "jmap Identity/set creates an identity, sends through it, destroys it",
		"needs -jmap and -smtp-sub-send (a relay)", checkJMAPIdentity)
	want("jmap", jmap, "jmap download refuses another account's blob", "needs -jmap", checkJMAPDownloadIsolation)
	want("jmap", jmap && *flagJMAPPushPoll > 0, "jmap WebSocket opened with a ticket alone pushes a StateChange",
		"needs -jmap and -jmap-push-poll", checkJMAPWebSocketTicket)
	want("jmap", jmap, "jmap forged client address header from an untrusted peer is ignored", "needs -jmap", checkJMAPForgedClientAddress)
	want("jmap", jmap && *flagJMAPUser != "" && *flagFTSUser != "",
		"jmap Email/query over full-text search",
		"needs -jmap, -jmap-user and -fts-user (the latter states that FTS is configured)", func() error {
			return checkJMAPFTSQuery(*flagJMAPUser)
		})
	// Gated on credentials: JMAP ships disabled, and a deployment that never
	// enabled it must not fail smoke over a service it does not run.
	want("jmap", jmap && *flagJMAPUser != "", "jmap header:* forms, headers, projection and property validation",
		"needs -jmap and -jmap-user", checkJMAPHeaderForms)

	return checks
}

// keepAreas narrows the gate to the areas named, so one protocol runs on its
// own. An area nothing declares is an error, not a run of nothing (#1734).
func keepAreas(checks []check, list string) ([]check, error) {
	if strings.TrimSpace(list) == "" {
		return checks, nil
	}
	known := map[string]bool{}
	for _, c := range checks {
		known[c.area] = true
	}
	want := map[string]bool{}
	for _, a := range strings.Split(list, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !known[a] {
			areas := slices.Sorted(maps.Keys(known))
			return nil, fmt.Errorf("no smoke check belongs to area %q; known areas: %s", a, strings.Join(areas, ", "))
		}
		want[a] = true
	}
	var kept []check
	for _, c := range checks {
		if want[c.area] {
			kept = append(kept, c)
		}
	}
	return kept, nil
}

// parseExemptions refuses an area no check declares: a typo must not read as
// a narrowed gate that quietly still demands everything.
func parseExemptions(list string, requireAll bool, checks []check) (map[string]bool, error) {
	known := map[string]bool{}
	for _, c := range checks {
		known[c.area] = true
	}
	// Alone the flag reads as "demand everything except this" while actually
	// demanding nothing, so it is rejected rather than silently inert.
	if strings.TrimSpace(list) != "" && !requireAll {
		return nil, fmt.Errorf("-require-all-except narrows -require-all, which is not set: nothing is being demanded")
	}
	exempt := map[string]bool{}
	for _, a := range strings.Split(list, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if !known[a] {
			areas := slices.Sorted(maps.Keys(known))
			return nil, fmt.Errorf("no smoke check belongs to area %q; known areas: %s", a, strings.Join(areas, ", "))
		}
		exempt[a] = true
	}
	return exempt, nil
}

// runChecks runs the gate and reports it whole: what ran, what failed, and
// what the deployment never asked for.
func runChecks(checks []check, requireAll bool, exempt map[string]bool, out io.Writer) summary {
	slog.Info("smoke: start", "total", len(checks))
	var failures []result
	var skipped, tolerated []check
	passed, exempted := 0, 0
	// An exemption only means something against a demand, so nothing may
	// report itself as exempt when nothing is demanded.
	forgiven := func(area string) bool { return requireAll && exempt[area] }
	for i, c := range checks {
		// Discovered mid-run, this is the same state as an unconfigured row and
		// takes the same path: a pass here would read as a verified surface.
		if c.skip == "" {
			slog.Info("smoke: run", "n", i+1, "total", len(checks), "check", c.name)
			err := c.fn()
			var unmeasurable unmeasurableError
			switch {
			case err == nil:
				passed++
				slog.Info("smoke: OK", "n", i+1, "total", len(checks), "check", c.name)
				continue
			case errors.As(err, &unmeasurable):
				c.skip = unmeasurable.reason
			default:
				slog.Error("smoke: FAIL", "n", i+1, "total", len(checks), "check", c.name, "err", err)
				failures = append(failures, result{c.name, err})
				continue
			}
		}
		{
			skipped = append(skipped, c)
			// An exemption forgives an area the deployment does not run; it
			// never forgives a check that ran and failed.
			if requireAll && !forgiven(c.area) {
				slog.Error("smoke: SKIP", "n", i+1, "total", len(checks), "check", c.name, "reason", c.skip)
				failures = append(failures, result{c.name, fmt.Errorf("not configured: %s", c.skip)})
				continue
			}
			if forgiven(c.area) {
				exempted++
			}
			tolerated = append(tolerated, c)
			slog.Warn("smoke: SKIP", "n", i+1, "total", len(checks), "check", c.name,
				"reason", c.skip, "area", c.area, "exempt", forgiven(c.area))
			continue
		}
	}

	// The whole intended gate, not the part that happened to be configured.
	slog.Info("smoke: summary", "checks", len(checks), "passed", passed,
		"failed", len(failures), "skipped", len(skipped), "exempt", exempted)
	// Only the skips not itemised as failures below: listing one twice reads
	// as two distinct problems.
	if len(tolerated) > 0 {
		fmt.Fprintf(out, "\n%d smoke check(s) skipped:\n", len(tolerated))
		for _, c := range tolerated {
			if forgiven(c.area) {
				fmt.Fprintf(out, "  - %s (%s; area %s exempt from -require-all)\n", c.name, c.skip, c.area)
				continue
			}
			fmt.Fprintf(out, "  - %s (%s)\n", c.name, c.skip)
		}
	}
	if len(failures) > 0 {
		fmt.Fprintf(out, "\n%d smoke check(s) failed:\n", len(failures))
		for _, f := range failures {
			fmt.Fprintf(out, "  - %s: %v\n", f.name, f.err)
		}
	}
	return summary{total: len(checks), passed: passed, failed: len(failures),
		skipped: len(skipped), exempt: exempted}
}

// ---- IMAP login (passdb drivers) -----------------------------------------

// checkIMAPLogin proves a LOGIN succeeds for one passdb driver, selecting
// INBOX to confirm the userdb resolved a mailbox too.
func checkIMAPLogin(user, pass string) error {
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("login %q: %w", user, err)
	}
	if _, err := c.selectFolder("INBOX"); err != nil {
		return fmt.Errorf("select INBOX: %w", err)
	}
	return nil
}

// checkIMAPLoginCase logs in as user and as user in capitals: with
// auth_username_format lowercasing, both select the same INBOX, the same
// UIDVALIDITY and the same count, not a second home made for the capitals.
func checkIMAPLoginCase(user, pass string) error {
	upper := strings.ToUpper(user)
	if upper == user {
		return fmt.Errorf("%q has no letter to put in capitals", user)
	}
	var seen [2]string
	for i, name := range []string{user, upper} {
		c, err := imapDial()
		if err != nil {
			return fmt.Errorf("dial: %w", err)
		}
		if err := c.login(name, pass); err != nil {
			c.close()
			return fmt.Errorf("login %q: %w", name, err)
		}
		lines, err := c.cmd("SELECT INBOX")
		c.close()
		if err != nil {
			return fmt.Errorf("%s: select INBOX: %w", name, err)
		}
		var uidvalidity, exists string
		for _, l := range lines {
			if _, v, ok := strings.Cut(l, "[UIDVALIDITY "); ok {
				uidvalidity, _, _ = strings.Cut(v, "]")
			}
			if n, ok := strings.CutSuffix(strings.TrimPrefix(l, "* "), " EXISTS"); ok {
				exists = n
			}
		}
		seen[i] = "UIDVALIDITY " + uidvalidity + ", " + exists + " messages"
	}
	if seen[0] != seen[1] {
		return fmt.Errorf("%s selected INBOX with %s, %s with %s: two mailboxes for one user", user, seen[0], upper, seen[1])
	}
	return nil
}

// ---- telemetry -----------------------------------------------------------

func checkHealth() error { return httpGet(*flagTelemetry + "/healthz") }
func checkReady() error  { return httpGet(*flagTelemetry + "/readyz") }

func httpGet(url string) error {
	c := &http.Client{Timeout: *flagTimeout}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, body)
	}
	return nil
}

// checkDirectorAPI asserts the admin API takes a bearer token and answers with
// a peer list. /ring, because /status is backends-only.

// directorAPIToken reads the token: the flag, then the service env var, then
// the shared admin one.
func directorAPIToken() string {
	if *flagDirectorAPIToken != "" {
		return *flagDirectorAPIToken
	}
	if t := os.Getenv("DIRECTOR_API_TOKEN"); t != "" {
		return t
	}
	return os.Getenv("YARILO_ADMIN_TOKEN")
}

// directorRowNeeds names what is missing, so the skip is actionable rather than
// a statement that something is absent.
func directorRowNeeds() string {
	switch {
	case *flagDirectorAPI == "" && directorAPIToken() == "":
		return "needs -director-api and a token (-director-api-token, or DIRECTOR_API_TOKEN / YARILO_ADMIN_TOKEN in the environment)"
	case *flagDirectorAPI == "":
		return "needs -director-api"
	default:
		return "needs a token: -director-api-token, or DIRECTOR_API_TOKEN / YARILO_ADMIN_TOKEN in the environment"
	}
}

func checkDirectorAPI() error {
	token := directorAPIToken()
	url := strings.TrimRight(*flagDirectorAPI, "/") + "/api/director/ring"
	c := &http.Client{Timeout: *flagTimeout}
	if strings.HasPrefix(url, "https://") {
		var err error
		if c, err = adminClient(*flagDirectorAPI); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// A three-member ring already exceeds 512 bytes, and a body cut mid-record
	// cannot be decoded at all (#1203).
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("director API rejected the token (HTTP %d) - the #755 plumbing is broken: %s", resp.StatusCode, body)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, body)
	}
	return checkDirectorStatusBody(body)
}

// directorStatus is the part of the status response this check reads. The
// field is "members", as membership.go and yarctl both name it.
type directorStatus struct {
	Self    string `json:"self"`
	Size    int    `json:"size"`
	Members []struct {
		Addr string `json:"addr"`
	} `json:"members"`
}

// checkDirectorStatusBody reads the ring the response describes: a substring
// match passes on any payload containing the word, errors included (#1203).
func checkDirectorStatusBody(body []byte) error {
	var st directorStatus
	if err := json.Unmarshal(body, &st); err != nil {
		return fmt.Errorf("director API status is not decodable: %w: %s", err, body)
	}
	if st.Size < 1 {
		return fmt.Errorf("director API reports a ring of %d members: %s", st.Size, body)
	}
	if len(st.Members) != st.Size {
		return fmt.Errorf("director API reports size %d but lists %d members: %s", st.Size, len(st.Members), body)
	}
	for i, m := range st.Members {
		if m.Addr == "" {
			return fmt.Errorf("director API member %d has no address: %s", i, body)
		}
	}
	return nil
}

// ---- POP3S (port 995) ----------------------------------------------------

func checkPOP3S() error {
	ep, err := pop3Endpoint()
	if err != nil {
		return err
	}
	conn, r, err := ep.dial()
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck
	if ep.mode == tlsSTARTTLS {
		// The upgrade consumed the greeting to send STLS into a settled
		// stream; CAPA follows with none of its own.
		return pop3Capabilities(conn, r)
	}
	greeting, err := readString(r)
	if err != nil {
		return fmt.Errorf("read greeting: %w", err)
	}
	if !strings.HasPrefix(greeting, "+OK") {
		return fmt.Errorf("unexpected POP3 greeting: %q", greeting)
	}
	return pop3Capabilities(conn, r)
}

// pop3Capabilities asks for CAPA and insists on the one capability a client
// needs to log in at all.
func pop3Capabilities(conn net.Conn, r *bufio.Reader) error {
	fmt.Fprintf(conn, "CAPA\r\n")
	resp, err := readString(r)
	if err != nil {
		return fmt.Errorf("CAPA response: %w", err)
	}
	if !strings.HasPrefix(resp, "+OK") {
		return fmt.Errorf("CAPA failed: %q", resp)
	}
	foundUSER := false
	for {
		line, err := readString(r)
		if err != nil {
			return fmt.Errorf("CAPA read: %w", err)
		}
		if line == "." {
			break
		}
		if strings.HasPrefix(line, "USER") {
			foundUSER = true
		}
	}
	if !foundUSER {
		return fmt.Errorf("CAPA missing USER capability")
	}
	fmt.Fprintf(conn, "QUIT\r\n")
	return nil
}

// readString is readLine against a reader the dial already holds: the greeting
// and any upgrade were read through it, so a second reader would lose bytes.
func readString(r *bufio.Reader) (string, error) {
	l, err := r.ReadString('\n')
	return strings.TrimRight(l, "\r\n"), err
}

// ---- LMTP login (port 24) ------------------------------------------------

// checkLMTPLogin reads the banner, sends LHLO and requires a 250 naming at
// least one known LMTP extension.
func checkLMTPLogin() error {
	addr := net.JoinHostPort(lmtpLoginHost(), *flagLMTPLoginPort)
	dialer := &net.Dialer{Timeout: *flagTimeout}
	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return fmt.Errorf("connect %s: %w", addr, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck

	banner, err := readLine(conn)
	if err != nil {
		return fmt.Errorf("read banner: %w", err)
	}
	if !strings.HasPrefix(banner, "220") {
		return fmt.Errorf("unexpected banner: %q", banner)
	}

	fmt.Fprintf(conn, "LHLO smoketest\r\n")
	gotOK := false
	for {
		line, err := readLine(conn)
		if err != nil {
			return fmt.Errorf("LHLO read: %w", err)
		}
		if strings.HasPrefix(line, "250-") || strings.HasPrefix(line, "250 ") {
			gotOK = true
			if strings.HasPrefix(line, "250 ") {
				break
			}
			continue
		}
		return fmt.Errorf("LHLO unexpected response: %q", line)
	}
	if !gotOK {
		return fmt.Errorf("LHLO: no 250 response received")
	}

	fmt.Fprintf(conn, "QUIT\r\n")
	return nil
}

// ---- SMTP MX (port 25) ---------------------------------------------------

// checkSMTPMX verifies the inbound listener answers EHLO, offers STARTTLS and
// keeps AUTH off the cleartext session: an MX takes mail, it does not log in.
func checkSMTPMX() error {
	conn, err := smtpDial(net.JoinHostPort(mxHost(), *flagSMTPMXPort), false)
	if err != nil {
		return err
	}
	defer conn.Close()

	caps, err := smtpEHLO(conn)
	if err != nil {
		return err
	}
	if !caps["STARTTLS"] {
		return fmt.Errorf("MX EHLO does not advertise STARTTLS: %v", capNames(caps))
	}
	for name := range caps {
		if strings.HasPrefix(name, "AUTH") {
			return fmt.Errorf("MX EHLO advertises %q before STARTTLS", name)
		}
	}
	smtpQuit(conn)
	return nil
}

// capNames names what was advertised, so a missing capability is read against
// the list that was there.
func capNames(caps map[string]bool) []string {
	names := make([]string, 0, len(caps))
	for name := range caps {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// checkSMTPSubmission requires AUTH PLAIN and STARTTLS in EHLO, then upgrades
// and reads the capabilities again.
func checkSMTPSubmission() error {
	tlsConn, caps2, err := submissionTLS()
	if err != nil {
		return err
	}
	defer tlsConn.Close()
	if !caps2["AUTH PLAIN"] {
		return fmt.Errorf("post-STARTTLS EHLO missing AUTH PLAIN")
	}
	if *flagIMAPUser != "" {
		if err := smtpSubmitTransaction(tlsConn, *flagIMAPUser, plainAuth(*flagIMAPUser, *flagIMAPPass)); err != nil {
			return err
		}
	}
	smtpQuit(tlsConn)
	return nil
}

// submissionTLS is a submission session past STARTTLS and its second EHLO.
func submissionTLS() (net.Conn, map[string]bool, error) {
	addr := net.JoinHostPort(smtpHost(), *flagSMTPSubPort)
	conn, err := smtpDial(addr, false)
	if err != nil {
		return nil, nil, err
	}
	caps, err := smtpEHLO(conn)
	if err != nil {
		conn.Close() //nolint:errcheck
		return nil, nil, err
	}
	if !caps["STARTTLS"] {
		conn.Close() //nolint:errcheck
		return nil, nil, fmt.Errorf("submission port did not advertise STARTTLS")
	}
	// AUTH before STARTTLS is lawful only with cleartext auth allowed, which
	// this check cannot see; the upgrade below settles it (#1855).

	// Perform STARTTLS upgrade.
	fmt.Fprintf(conn, "STARTTLS\r\n")
	line, err := readLine(conn)
	if err == nil && !strings.HasPrefix(line, "220") {
		err = fmt.Errorf("unexpected response %q", line)
	}
	if err != nil {
		conn.Close() //nolint:errcheck
		return nil, nil, fmt.Errorf("STARTTLS: %w", err)
	}
	tlsConn := tls.Client(conn, publicTLS(smtpHost()))
	if err := tlsConn.HandshakeContext(context.Background()); err != nil {
		conn.Close() //nolint:errcheck
		return nil, nil, fmt.Errorf("STARTTLS TLS handshake: %w", err)
	}
	caps2, err := smtpEHLO(tlsConn)
	if err != nil {
		tlsConn.Close() //nolint:errcheck
		return nil, nil, fmt.Errorf("post-STARTTLS EHLO: %w", err)
	}
	return tlsConn, caps2, nil
}

func plainAuth(user, pass string) string {
	return "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00"+user+"\x00"+pass))
}

// smtpSubmitTransaction: AUTH is where the login pod hands off to the backend
// (#2133); RSET, not DATA, so no mailbox the other rows count changes.
func smtpSubmitTransaction(conn net.Conn, user, auth string) error {
	for _, step := range []struct{ cmd, want string }{
		{auth, "235"},
		{"MAIL FROM:<" + user + ">", "250"},
		{"RCPT TO:<" + user + ">", "250"},
		{"RSET", "250"},
	} {
		fmt.Fprintf(conn, "%s\r\n", step.cmd)
		line, err := smtpReply(conn)
		if err != nil {
			return fmt.Errorf("%s: read response: %w", strings.Fields(step.cmd)[0], err)
		}
		if !strings.HasPrefix(line, step.want) {
			return fmt.Errorf("%s: unexpected response %q", strings.Fields(step.cmd)[0], line)
		}
	}
	return nil
}

// checkSMTPProxyProtocol sends a PROXY header and requires the address it
// claims to reach the server, not merely a banner in reply.
// proxyClaimed is the client the PROXY header names (RFC 5737): only the
// header can put it there, and it is outside every trusted network.
const proxyClaimed = "203.0.113.7"

// proxyConnect dials the PROXY port of the MX, sends the header and reads the
// banner; row prefixes the errors.
func proxyConnect(row string) (net.Conn, error) {
	port := *flagProxyPort
	if port == "" {
		port = *flagSMTPMXPort
	}
	// tcp4, so the header's family is the connection's: a v6 client reaching a
	// v4 listener can only guess at the address the server saw.
	addr := net.JoinHostPort(mxHost(), port)
	dialer := &net.Dialer{Timeout: *flagTimeout}
	conn, err := dialer.Dial("tcp4", addr)
	if err != nil {
		return nil, fmt.Errorf("%s: connect %s: %w", row, addr, err)
	}
	conn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck
	// Both fields are addresses, never names: PROXY v1 carries addresses, and a
	// header a parser refuses is a red row about nothing.
	local, lerr := proxyAddrOf(conn.RemoteAddr())
	if lerr != nil {
		conn.Close() //nolint:errcheck
		return nil, fmt.Errorf("%s: %w", row, lerr)
	}
	fmt.Fprintf(conn, "PROXY TCP4 %s %s 12345 %s\r\n", proxyClaimed, local, port)
	banner, err := readLine(conn)
	if err != nil {
		conn.Close() //nolint:errcheck
		return nil, fmt.Errorf("%s: read banner: %w", row, err)
	}
	if !strings.HasPrefix(banner, "220") {
		conn.Close() //nolint:errcheck
		return nil, fmt.Errorf("%s: unexpected banner %q", row, banner)
	}
	return conn, nil
}

func checkSMTPProxyProtocol() error {
	marker := "xproxy-" + uniqueID()
	conn, err := proxyConnect("PROXY")
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := proxySendProbe(conn, marker); err != nil {
		return err
	}

	// The banner alone says the header was tolerated, not that the address in
	// it was taken: the stamp on the delivered message is what says that.
	received, folder, err := waitForReceivedHeaders(*flagIMAPUser, *flagIMAPPass, marker)
	if err != nil {
		return fmt.Errorf("PROXY: %w", err)
	}
	// Where the probe lands is spam policy, not transport: the probe claims the
	// recipient's own domain from an address outside its SPF.
	slog.Info("smoke: PROXY probe delivered", "folder", folder, "marker", marker)
	if !strings.Contains(received, proxyClaimed) {
		return fmt.Errorf("PROXY: the delivered message records no %s in Received: %s", proxyClaimed, received)
	}
	return nil
}

// proxyAddrOf takes the address side of a dialled peer, which is what the
// header's destination field is.
func proxyAddrOf(addr net.Addr) (string, error) {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return "", fmt.Errorf("the connected address %q is not host:port: %w", addr, err)
	}
	if net.ParseIP(host) == nil {
		return "", fmt.Errorf("the connected address %q is not an IP", host)
	}
	return host, nil
}

// proxyProbeSender is a sender in the recipient's own domain: an MX worth the
// name refuses a sender whose domain does not resolve.
func proxyProbeSender(rcpt string) string {
	at := strings.LastIndex(rcpt, "@")
	if at < 0 {
		return rcpt
	}
	return "proxy-probe" + rcpt[at:]
}

// proxySendProbe drives the SMTP session that follows the PROXY header.
func proxySendProbe(conn net.Conn, marker string) error {
	return mxSendProbe(conn, "PROXY", *flagIMAPUser, marker)
}

// mxSendProbe sends one message marked with marker to rcpt, after the banner.
func mxSendProbe(conn net.Conn, row, rcpt, marker string) error {
	step := func(what, line, want string) error {
		fmt.Fprintf(conn, "%s\r\n", line)
		resp, err := readLine(conn)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", row, what, err)
		}
		for strings.HasPrefix(resp, want+"-") {
			if resp, err = readLine(conn); err != nil {
				return fmt.Errorf("%s: %s: %w", row, what, err)
			}
		}
		if !strings.HasPrefix(resp, want) {
			return fmt.Errorf("%s: %s answered %q, want %s", row, what, resp, want)
		}
		return nil
	}
	if err := step("EHLO", "EHLO smoketest.invalid", "250"); err != nil {
		return err
	}
	if err := step("MAIL FROM", "MAIL FROM:<"+proxyProbeSender(rcpt)+">", "250"); err != nil {
		return err
	}
	if err := step("RCPT TO", "RCPT TO:<"+rcpt+">", "250"); err != nil {
		return err
	}
	if err := step("DATA", "DATA", "354"); err != nil {
		return err
	}
	fmt.Fprintf(conn, "Subject: %s\r\nFrom: <%s>\r\nTo: <%s>\r\n\r\nprobe\r\n.\r\n",
		marker, proxyProbeSender(rcpt), rcpt)
	resp, err := readLine(conn)
	if err != nil {
		return fmt.Errorf("%s: end-of-data: %w", row, err)
	}
	if !strings.HasPrefix(resp, "250") {
		return fmt.Errorf("%s: the probe was not accepted: %s", row, resp)
	}
	fmt.Fprintf(conn, "QUIT\r\n")
	return nil
}

// checkSMTPXClient connects to MX and verifies EHLO advertises XCLIENT.
// Only run when -xclient flag is set (requires xclient: true in config).
func checkSMTPXClient() error {
	port := *flagXClientPort
	if port == "" {
		port = *flagSMTPMXPort
	}
	conn, err := smtpDial(net.JoinHostPort(mxHost(), port), false)
	if err != nil {
		return err
	}
	defer conn.Close()

	caps, err := smtpEHLO(conn)
	if err != nil {
		return err
	}
	if !caps["XCLIENT"] {
		return fmt.Errorf("MX port did not advertise XCLIENT in EHLO")
	}
	smtpQuit(conn)
	return nil
}

// ---- SMTP helpers --------------------------------------------------------

// smtpDial opens a raw TCP connection and reads the 220 banner.
func smtpDial(addr string, _ bool) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: *flagTimeout}
	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("connect %s: %w", addr, err)
	}
	conn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck

	banner, err := readLine(conn)
	if err != nil {
		conn.Close() //nolint:errcheck
		return nil, fmt.Errorf("read banner: %w", err)
	}
	if !strings.HasPrefix(banner, "220") {
		conn.Close() //nolint:errcheck
		return nil, fmt.Errorf("unexpected banner: %q", banner)
	}
	return conn, nil
}

// smtpEHLO sends EHLO and returns the set of advertised capabilities.
// Keys are normalised: "AUTH PLAIN", "STARTTLS", "XCLIENT", "PIPELINING", …
func smtpEHLO(conn net.Conn) (map[string]bool, error) {
	fmt.Fprintf(conn, "EHLO smoketest\r\n")
	caps := make(map[string]bool)
	for {
		line, err := readLine(conn)
		if err != nil {
			return nil, fmt.Errorf("EHLO read: %w", err)
		}
		last := strings.HasPrefix(line, "250 ")
		if !last && !strings.HasPrefix(line, "250-") {
			return nil, fmt.Errorf("EHLO unexpected: %q", line)
		}
		addEHLOCap(caps, line[4:])
		if last {
			break
		}
	}
	return caps, nil
}

// addEHLOCap records a line under its name and under name + each parameter:
// "AUTH PLAIN LOGIN" answers for "AUTH" and "AUTH PLAIN" (#1855).
func addEHLOCap(caps map[string]bool, line string) {
	caps[line] = true
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return
	}
	name := strings.ToUpper(fields[0])
	caps[name] = true
	for _, param := range fields[1:] {
		caps[name+" "+strings.ToUpper(param)] = true
	}
}

func smtpQuit(conn net.Conn) {
	fmt.Fprintf(conn, "QUIT\r\n")
}

// ---- ManageSieve (RFC 5804, port 4190) -----------------------------------

// checkManageSieve authenticates and runs a full script cycle, from LISTSCRIPTS
// through SETACTIVE to DELETESCRIPT.
func checkManageSieve() error {
	if *flagManageSieveUser == "" {
		return fmt.Errorf("-managesieve-user is required for ManageSieve check")
	}

	conn, err := msieveDial()
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()

	if err := msieveAuth(conn, *flagManageSieveUser, *flagManageSievePass); err != nil {
		return err
	}

	// LISTSCRIPTS
	fmt.Fprintf(conn, "LISTSCRIPTS\r\n")
	if err := msieveDrainUntilOK(conn); err != nil {
		return fmt.Errorf("LISTSCRIPTS: %w", err)
	}

	// PUTSCRIPT - non-synchronising literal ({N+}) so no continuation needed.
	const scriptName = "smoke-check.sieve"
	const scriptBody = "keep;\n"
	fmt.Fprintf(conn, "PUTSCRIPT %q {%d+}\r\n%s\r\n", scriptName, len(scriptBody), scriptBody)
	line, err := readLine(conn)
	if err != nil {
		return fmt.Errorf("PUTSCRIPT response: %w", err)
	}
	if !strings.HasPrefix(line, "OK") {
		return fmt.Errorf("PUTSCRIPT failed: %q", line)
	}

	// GETSCRIPT - server responds with {N}\r\n<data>\r\nOK ...
	fmt.Fprintf(conn, "GETSCRIPT %q\r\n", scriptName)
	litHdr, err := readLine(conn)
	if err != nil {
		return fmt.Errorf("GETSCRIPT literal header: %w", err)
	}
	if !strings.HasPrefix(litHdr, "{") {
		return fmt.Errorf("GETSCRIPT unexpected: %q", litHdr)
	}
	sizeStr := strings.TrimSuffix(strings.TrimPrefix(litHdr, "{"), "}")
	size, err := strconv.Atoi(strings.TrimSpace(sizeStr))
	if err != nil {
		return fmt.Errorf("GETSCRIPT literal size %q: %w", litHdr, err)
	}
	got := make([]byte, size)
	if _, err := io.ReadFull(conn, got); err != nil {
		return fmt.Errorf("GETSCRIPT body: %w", err)
	}
	if !bytes.Equal(got, []byte(scriptBody)) {
		return fmt.Errorf("GETSCRIPT content mismatch: got %q want %q", got, scriptBody)
	}
	// Drain trailing CRLF + OK line.
	if err := msieveDrainUntilOK(conn); err != nil {
		return fmt.Errorf("GETSCRIPT trailing: %w", err)
	}

	// SETACTIVE - activate the script.
	fmt.Fprintf(conn, "SETACTIVE %q\r\n", scriptName)
	line, err = readLine(conn)
	if err != nil {
		return fmt.Errorf("SETACTIVE response: %w", err)
	}
	if !strings.HasPrefix(line, "OK") {
		return fmt.Errorf("SETACTIVE failed: %q", line)
	}

	// SETACTIVE "" - deactivate so we can delete.
	fmt.Fprintf(conn, "SETACTIVE \"\"\r\n")
	line, err = readLine(conn)
	if err != nil {
		return fmt.Errorf("SETACTIVE deactivate response: %w", err)
	}
	if !strings.HasPrefix(line, "OK") {
		return fmt.Errorf("SETACTIVE deactivate failed: %q", line)
	}

	// DELETESCRIPT
	fmt.Fprintf(conn, "DELETESCRIPT %q\r\n", scriptName)
	line, err = readLine(conn)
	if err != nil {
		return fmt.Errorf("DELETESCRIPT response: %w", err)
	}
	if !strings.HasPrefix(line, "OK") {
		return fmt.Errorf("DELETESCRIPT failed: %q", line)
	}

	// The answer is read before closing: dropping the socket mid-reply is the
	// shape that leaked a session per run (#1404).
	fmt.Fprintf(conn, "LOGOUT\r\n")
	if line, err := readLine(conn); err != nil {
		return fmt.Errorf("LOGOUT response: %w", err)
	} else if !strings.HasPrefix(line, "OK") && !strings.HasPrefix(line, "BYE") {
		return fmt.Errorf("LOGOUT failed: %q", line)
	}
	return nil
}

// msieveDrainUntilOK reads and discards ManageSieve response lines until a
// line starting with "OK" is found. Returns an error if "NO" or "BYE" is seen.
func msieveDrainUntilOK(conn net.Conn) error {
	for {
		line, err := readLine(conn)
		if err != nil {
			return err
		}
		if strings.HasPrefix(line, "OK") {
			return nil
		}
		if strings.HasPrefix(line, "NO") || strings.HasPrefix(line, "BYE") {
			return fmt.Errorf("server error: %q", line)
		}
	}
}

// ---- low-level -----------------------------------------------------------

func readLine(r io.Reader) (string, error) {
	var buf []byte
	b := make([]byte, 1)
	for {
		_, err := r.Read(b)
		if err != nil {
			return "", err
		}
		if b[0] == '\n' {
			break
		}
		buf = append(buf, b[0])
	}
	return strings.TrimRight(string(buf), "\r"), nil
}

// probeFolders are where a delivered probe may land: spam policy can file a
// probe into Junk, and the check is about the delivery, not the folder.
var probeFolders = []string{"INBOX", "Junk"}

// waitForReceivedHeaders returns the Received headers of the probe, which is
// where the server writes the address it took the connection to be from, and
// the folder it was found in.
func waitForReceivedHeaders(user, pass, marker string) (string, string, error) {
	c, err := imapDial()
	if err != nil {
		return "", "", err
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return "", "", fmt.Errorf("login %q: %w", user, err)
	}
	return findProbe(c, marker)
}

// findProbe looks for the one message carrying marker in each of probeFolders
// until the budget runs out.
func findProbe(c *imapClient, marker string) (string, string, error) {
	deadline := time.Now().Add(*flagTimeout * 3)
	for {
		for _, folder := range probeFolders {
			if _, err := c.selectFolder(folder); err != nil {
				// An account without Junk holds no probe there; INBOX always
				// exists, so failing to open it is its own fault.
				if folder == "INBOX" {
					return "", "", fmt.Errorf("select INBOX: %w", err)
				}
				continue
			}
			uids, err := c.uidSearch("HEADER SUBJECT " + marker)
			if err != nil {
				return "", "", fmt.Errorf("uid search %s: %w", folder, err)
			}
			if len(uids) > 1 {
				return "", "", fmt.Errorf("%d messages in %s carry the marker %s; the probe is not identifiable", len(uids), folder, marker)
			}
			if len(uids) == 1 {
				lines, err := c.cmd(fmt.Sprintf("UID FETCH %s (BODY.PEEK[HEADER.FIELDS (RECEIVED)])", uids[0]))
				if err != nil {
					return "", "", fmt.Errorf("uid fetch received: %w", err)
				}
				return strings.Join(lines, " "), folder, nil
			}
		}
		if time.Now().After(deadline) {
			return "", "", fmt.Errorf("the probe never became visible over imap in %s (marker %s)", strings.Join(probeFolders, " or "), marker)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
