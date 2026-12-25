// yarctl is the yarilo operator CLI. Each subsystem lives under a top-level
// plane: director (yarilo-director admin API, default :9103) and backend
// (yarilo-backend-api admin API, default 127.0.0.1:9105). Global flags --url/--token
// select the director plane; --backend-url/--backend-token select the backend
// plane. When YARILO_ADMIN_TYPE is set the plane is implicit and the first
// argument is the service/command directly (no plane prefix).
package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
)

var (
	apiURL   string
	apiToken string

	backendAPIURL   string
	backendAPIToken string
	backendAPIPort  int    // per-user routing: pod backend-api port
	routeFlag       string // "auto" | "true" | "false"
	routeByUser     bool   // resolved: route per-user backend ops via director LOOKUP

	policydURL   string
	policydToken string

	// Internal-mTLS client config for the director/backend-api HTTP hops:
	// client cert/key, the CA that signed the server cert, and the ServerName
	// to verify against (the internal cert SAN, e.g. "yarilo-internal"), since
	// the URL host is usually an IP or localhost that never matches the SAN.
	tlsCert       string
	tlsKey        string
	tlsCA         string
	tlsServerName string

	outputFormat string
)

// registerGlobalFlags (re)registers the position-independent global flags on
// flag.CommandLine, so tests can populate the registry extractGlobalFlags scans.
func registerGlobalFlags() {
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	flag.StringVar(&apiURL, "url", envOr("YARILO_ADMIN_URL", "http://localhost:9103"), "Director API base URL (used by 'director' subcommand)")
	flag.StringVar(&apiToken, "token", envOr("YARILO_ADMIN_TOKEN", envOr("DIRECTOR_API_TOKEN", "")), "Director API bearer token")
	flag.StringVar(&backendAPIURL, "backend-url", envOr("YARILO_BACKEND_API_URL", "http://localhost:9105"), "yarilo-backend-api base URL (used by 'backend ...' subcommands)")
	flag.StringVar(&backendAPIToken, "backend-token", envOr("YARILO_BACKEND_API_TOKEN", envOr("BACKEND_API_TOKEN", "")), "yarilo-backend-api bearer token")
	flag.StringVar(&policydURL, "policyd-url", envOr("YARILO_POLICYD_URL", "https://localhost:12342"), "yarilo-policyd admin port base URL (used by 'policyd ...' subcommands)")
	flag.StringVar(&policydToken, "policyd-token", envOr("YARILO_POLICYD_TOKEN", ""), "yarilo-policyd admin bearer token")
	flag.IntVar(&backendAPIPort, "backend-port", envOrInt("YARILO_BACKEND_API_PORT", 9105), "backend-api port on the resolved pod (per-user routing, #792)")
	flag.StringVar(&routeFlag, "route-by-user", envOr("YARILO_ADMIN_ROUTE_BY_USER", "auto"), "Route per-user backend ops to the user's pod via a director LOOKUP: auto (on when a director URL is configured) | true | false (escape hatch: talk to --backend-url directly)")
	flag.StringVar(&tlsCert, "tls-cert", envOr("YARILO_ADMIN_TLS_CERT", ""), "internal mTLS client cert for the director / backend-api HTTP endpoints (#954)")
	flag.StringVar(&tlsKey, "tls-key", envOr("YARILO_ADMIN_TLS_KEY", ""), "internal mTLS client key for the director / backend-api HTTP endpoints")
	flag.StringVar(&tlsCA, "tls-ca", envOr("YARILO_ADMIN_TLS_CA", ""), "CA that signed the director / backend-api server cert; enables HTTPS/mTLS when set")
	flag.StringVar(&tlsServerName, "tls-server-name", envOr("YARILO_ADMIN_TLS_SERVER_NAME", ""), "ServerName to verify the admin server cert against (internal cert SAN, e.g. yarilo-internal)")
	flag.StringVar(&outputFormat, "O", "human", "Output format: human or json")
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))

	registerGlobalFlags()

	// Global flags are position-independent: pull them out of the whole argv
	// wherever they appear, leaving the plane/command/subcommand tokens for
	// dispatch. flag.Parse alone stops at the plane word and drops any trailing
	// global flag.
	globals, rest := extractGlobalFlags(os.Args[1:])
	_ = flag.CommandLine.Parse(globals) // ExitOnError: bad global value already exits

	switch outputFormat {
	case "human", "json":
	default:
		fmt.Fprintf(os.Stderr, "yarctl: unknown output format %q (valid: human, json)\n", outputFormat)
		os.Exit(1)
	}

	applyPlaneEnv()

	// Resolve per-user routing. "auto" turns routing on when a director URL was
	// explicitly configured (env or --url flag), the co-located topology. A bare
	// default director URL (no env, no flag) means standalone, so routing stays
	// off and the fixed --backend-url is used unchanged.
	switch strings.ToLower(routeFlag) {
	case "true", "on", "yes", "1":
		routeByUser = true
	case "false", "off", "no", "0":
		routeByUser = false
	default: // auto
		// Key ONLY on director-plane signals. YARILO_API_URL is plane-ambiguous
		// (adminBackendEnv sets it to the backend API), so counting it here
		// false-positives inside a backend pod: routing on with no director to
		// LOOKUP against. A real director is signalled by YARILO_ADMIN_URL (the
		// adminDirectorEnv var) or an explicit --url.
		directorConfigured := os.Getenv("YARILO_ADMIN_URL") != "" || flagSet("url")
		routeByUser = directorConfigured
	}

	args := rest
	if len(args) == 0 {
		printUsage()
		return
	}
	if a := args[0]; a == "-h" || a == "--help" || a == "help" {
		printUsage()
		os.Exit(0)
	}

	if err := dispatch(args); err != nil {
		if !errors.Is(err, errConfigRefused) { // the reason is printed already
			fmt.Fprintln(os.Stderr, "error:", err)
		}
		var ee *exitError
		if errors.As(err, &ee) {
			os.Exit(ee.code)
		}
		os.Exit(1)
	}
}

// applyPlaneEnv lets YARILO_API_URL / YARILO_API_TOKEN, which the chart sets in
// every pod, override the URL and token of the plane YARILO_ADMIN_TYPE names.
func applyPlaneEnv() {
	if v := os.Getenv("YARILO_API_URL"); v != "" {
		switch os.Getenv("YARILO_ADMIN_TYPE") {
		case "backend":
			backendAPIURL = v
		case "director":
			apiURL = v
		case "policyd":
			policydURL = v
		}
	}
	if v := os.Getenv("YARILO_API_TOKEN"); v != "" {
		switch os.Getenv("YARILO_ADMIN_TYPE") {
		case "backend":
			backendAPIToken = v
		case "director":
			apiToken = v
		case "policyd":
			policydToken = v
		}
	}
}

func dispatch(args []string) error {
	// `wait` is a plane-independent dependency probe (used as a k8s startupProbe),
	// not an admin operation. Recognise it BEFORE YARILO_ADMIN_TYPE routes the
	// args into a plane, otherwise a backend container (YARILO_ADMIN_TYPE=backend)
	// dispatches `wait` as a backend service and fails.
	if len(args) > 0 && args[0] == "wait" {
		return dispatchWait(args[1:])
	}
	// Local, like wait: reads the configuration file, calls no service.
	if len(args) > 0 && args[0] == "config" {
		return dispatchConfig(args[1:], os.Stdout, os.Stderr)
	}
	// policyd is another service, not this container's plane: the admin
	// certificate it accepts is in the backend-api container.
	if len(args) > 0 && args[0] == "policyd" {
		return dispatchPolicyd(args[1:])
	}

	// When YARILO_ADMIN_TYPE is set the plane is implicit: first arg is the
	// service/command directly. It stays ACCEPTED though -- every usage string
	// and doc prints one, so rejecting it answers a correct command with an
	// error about service names (#1188). A word naming ANOTHER plane is a real
	// mistake and says so.
	adminType := os.Getenv("YARILO_ADMIN_TYPE")
	if adminType != "" {
		if len(args) > 0 {
			switch args[0] {
			case adminType:
				args = args[1:]
			case "auth":
				// The backend's own API serves the auth cache commands and the
				// password tests.
				if adminType == "backend" && len(args) > 1 && slices.Contains([]string{"cache", "test", "login", "lookup"}, args[1]) {
					return dispatchAuth(args[1:])
				}
				return fmt.Errorf("this container serves the %s plane (YARILO_ADMIN_TYPE=%s), so %q addresses a different one - drop it or run yarctl elsewhere",
					adminType, adminType, args[0])
			case "backend", "director":
				return fmt.Errorf("this container serves the %s plane (YARILO_ADMIN_TYPE=%s), so %q addresses a different one - drop it or run yarctl elsewhere",
					adminType, adminType, args[0])
			}
		}
		switch adminType {
		case "backend":
			return dispatchBackend(args)
		case "director":
			return dispatchDirector(args)
		case "auth":
			return dispatchAuth(args)
		case "policyd":
			return dispatchPolicyd(args)
		default:
			return fmt.Errorf("unknown YARILO_ADMIN_TYPE %q - valid values: backend, director, auth, policyd", adminType)
		}
	}

	switch args[0] {
	case "wait":
		return dispatchWait(args[1:])
	case "director":
		return dispatchDirector(args[1:])
	case "backend":
		return dispatchBackend(args[1:])
	case "auth":
		return dispatchAuth(args[1:])
	case "policyd":
		return dispatchPolicyd(args[1:])
	case "user":
		// Shorthand: yarctl user <cmd> always hits the backend plane.
		return dispatchUser(args[1:])
	case "warden":
		// Shorthand: yarctl warden <cmd> introspects via the backend plane.
		return dispatchWarden(args[1:])
	default:
		return fmt.Errorf("unknown plane %q - available: director, backend, auth, policyd, wait\n(tip: set YARILO_ADMIN_TYPE=backend to skip the plane prefix)", args[0])
	}
}

func dispatchBackend(args []string) error {
	if len(args) == 0 {
		printBackendUsage()
		return nil
	}
	switch args[0] {
	case "dict":
		return dispatchDict(args[1:])
	case "mailbox":
		return dispatchMailbox(args[1:])
	case "welcome":
		return dispatchWelcome(args[1:])
	case "autoexpunge":
		return dispatchAutoexpunge(args[1:])
	case "folder":
		return dispatchFolder(args[1:])
	case "user":
		return dispatchUser(args[1:])
	case "index":
		return dispatchIndex(args[1:])
	case "mdbox":
		return dispatchMdbox(args[1:])
	case "subscriptions", "subs":
		return dispatchSubs(args[1:])
	case "specialuse":
		return dispatchSpecialUse(args[1:])
	case "sieve":
		return dispatchSieve(args[1:])
	case "metadata":
		return dispatchMetadata(args[1:])
	case "acl":
		return dispatchACL(args[1:])
	case "who":
		return dispatchWho(args[1:])
	case "sessions":
		return dispatchSessions(args[1:])
	case "quota":
		return dispatchQuota(args[1:])
	case "fts":
		return dispatchFTS(args[1:])
	case "crypt":
		return dispatchCrypt(args[1:])
	case "warden":
		// warden introspection runs against the backend plane, so it must resolve
		// here too: the backend-api container sets YARILO_ADMIN_TYPE=backend, which
		// routes `yarctl warden dump` through dispatchBackend rather than the
		// top-level shorthand.
		return dispatchWarden(args[1:])
	default:
		return fmt.Errorf("unknown backend service %q - available: dict, folder, user, index, mdbox, subscriptions, specialuse, sieve, metadata, acl, who, sessions, quota, fts, crypt, warden, autoexpunge", args[0])
	}
}

func printUsage() {
	adminType := os.Getenv("YARILO_ADMIN_TYPE")
	if adminType != "" {
		fmt.Printf(`yarctl - yarilo operator CLI (plane: %s)

YARILO_ADMIN_TYPE=%s is set - plane prefix is implicit.

Usage:
  yarctl <service> <command> [args...]

`, adminType, adminType)
		switch adminType {
		case "backend":
			printBackendUsage()
		case "director":
			fmt.Println("Run 'yarctl status|dump|map|backends|users|ring' directly.")
		case "policyd":
			printPolicydUsage()
		}
		return
	}
	fmt.Println(`yarctl - yarilo operator CLI

Usage:
  yarctl [global-flags] <plane> <command> [args...]
  (global flags may appear in any position, e.g. trailing: yarctl director ring status -O json)

Global flags:
  -O human|json    Output format (default: human); human renderers added per command over time
  --url            Director API base URL (env: YARILO_ADMIN_URL,  default: http://localhost:9103)
  --token          Director API bearer token (env: YARILO_ADMIN_TOKEN)
  --backend-url    Backend API base URL (env: YARILO_BACKEND_API_URL, default: http://localhost:9105)
  --backend-token  Backend API bearer token (env: YARILO_BACKEND_API_TOKEN)
  --policyd-url    yarilo-policyd admin URL (env: YARILO_POLICYD_URL, default: https://localhost:12342)
  --policyd-token  yarilo-policyd admin bearer token (env: YARILO_POLICYD_TOKEN)
  --tls-ca         CA for the director/backend-api server cert; enables HTTPS/mTLS (env: YARILO_ADMIN_TLS_CA)
  --tls-cert       Internal mTLS client cert (env: YARILO_ADMIN_TLS_CERT)
  --tls-key        Internal mTLS client key (env: YARILO_ADMIN_TLS_KEY)
  --tls-server-name  ServerName to verify the admin cert against, e.g. yarilo-internal (env: YARILO_ADMIN_TLS_SERVER_NAME)

Planes:
  director  - manage the yarilo-director cluster (ring, backends, users, peers)
  backend   - manage a backend's storage state (dict, acl, quota, folder, user, ...)
  auth      - query yarilo-auth userdb/passdb
  policyd   - limits, used and state of a mailbox, counter reset, counters (yarilo-policyd)

Shorthand (no plane prefix):
  user      - alias for 'backend user'
  subs      - alias for 'backend subscriptions'
  warden    - connection-accounting introspection (warden dump), via the backend plane
  fts       - search index status, rescan and optimize, via the backend plane
  wait      - block until the given URLs answer (init containers, scripts)

Tip: set YARILO_ADMIN_TYPE=backend|director|auth|policyd to skip the plane prefix entirely.

Run 'yarctl <plane>' with no command for that plane's usage.`)
}

func printBackendUsage() {
	fmt.Println(`yarctl backend <service> <command>

Services:
  dict          - pkg/dict KV-store ops (lookup, iterate, set, unset, atomic-inc, expire-scan, commit-batch, drivers, exists)
  acl           - RFC 4314 access control on mailboxes
  quota         - RFC 9208 quota counters (show, recalc, set)
  folder        - mailbox listing, GUID lookup, special-use queries
  user          - userdb queries
  index         - fileindex ops
  mdbox         - mdbox map ops
  subscriptions - IMAP SUBSCRIBE state
  specialuse    - special-use annotations
  sieve         - a user's Sieve scripts (list, get, put, delete, activate)
  metadata      - IMAP METADATA (RFC 5464)
  mailbox       - message retrieval and save (mailbox message get|save)
  welcome       - the welcome texts (welcome template list|get)
  autoexpunge   - run the folders' expunge rules (autoexpunge run <user|mask>... | --all)
  who           - active session listing
  sessions      - session management (kick)
  crypt         - mail encryption at rest: status, re-encryption, keys

Run 'yarctl backend <service>' with no command for that service's usage.`)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envOrInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// flagSet reports whether a flag was explicitly passed on the command line.
func flagSet(name string) bool {
	found := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}
