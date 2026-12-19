package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/emersion/go-sasl"
)

func dispatchAuth(args []string) error {
	if len(args) == 0 {
		printAuthUsage()
		return nil
	}
	switch args[0] {
	case "cache":
		return dispatchAuthCache(args[1:])
	case "test":
		return cmdAuthTest("test", args[1:])
	case "login":
		return cmdAuthTest("login", args[1:])
	case "lookup":
		return cmdAuthLookup(args[1:])
	case "scram-verifier":
		return cmdAuthSCRAMVerifier(args[1:])
	default:
		return fmt.Errorf("unknown auth command %q - available: cache, test, login, lookup, scram-verifier", args[0])
	}
}

// cmdAuthSCRAMVerifier reads a plain password (from --password or
// stdin) and prints a {SCRAM-SHA-<mech>} verifier blob suitable
// for dropping into the SQL `password` column. The plain password
// never crosses any network boundary - derivation runs locally.
//
// Usage:
//
//	yarctl auth scram-verifier [--mech sha256|sha1] [--iterations N] [--password X]
//
// --mech defaults to sha256 (preferred for new deployments). sha1
// is provided for legacy clients (older Thunderbird, Apple Mail
// fallback) that only speak SCRAM-SHA-1.
//
// When --password is omitted, the command reads one line from
// stdin (with prompt suppression so terminal echo can be
// disabled by the surrounding shell, e.g.
// `stty -echo; yarctl auth scram-verifier; stty echo`).
func cmdAuthSCRAMVerifier(args []string) error {
	fs := flag.NewFlagSet("scram-verifier", flag.ContinueOnError)
	mech := fs.String("mech", "sha256", "digest family: sha256 (default) | sha1 (legacy)")
	iterations := fs.Int("iterations", 0, "PBKDF2 iteration count (0 = library default: 600000)")
	password := fs.String("password", "", "plain password (omit to read from stdin)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	plain := *password
	if plain == "" {
		fmt.Fprint(os.Stderr, "Password: ")
		buf, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		plain = strings.TrimRight(buf, "\r\n")
	}
	if plain == "" {
		return errors.New("empty password")
	}
	var (
		creds  *sasl.ScramCredentials
		scheme string
		err    error
	)
	switch strings.ToLower(*mech) {
	case "sha256", "scram-sha-256":
		creds, err = sasl.GenerateScramSha256Credentials(plain, *iterations)
		scheme = "SCRAM-SHA-256"
	case "sha1", "scram-sha-1":
		creds, err = sasl.GenerateScramSha1Credentials(plain, *iterations)
		scheme = "SCRAM-SHA-1"
	default:
		return fmt.Errorf("unknown --mech %q (want sha256 or sha1)", *mech)
	}
	if err != nil {
		return err
	}
	fmt.Printf("{%s}%s\n", scheme, sasl.EncodeScramCredentials(creds))
	return nil
}

func dispatchAuthCache(args []string) error {
	if len(args) == 0 {
		printAuthCacheUsage()
		return nil
	}
	switch args[0] {
	case "flush":
		return cmdAuthCacheFlush(args[1:])
	case "status":
		return cmdAuthCacheStatus(args[1:])
	default:
		return fmt.Errorf("unknown auth cache command %q - available: flush, status", args[0])
	}
}

// cmdAuthCacheFlush asks backend-api to flush the auth cache; backend-api
// passes it to yarilo-auth. No mask asks for a full flush, sent as all so the
// API never reads a request without masks as one.
func cmdAuthCacheFlush(args []string) error {
	body := map[string]any{"masks": args}
	if len(args) == 0 {
		body = map[string]any{"all": true}
	}
	// Not routed by user: the cache belongs to yarilo-auth, any backend-api reaches it.
	data, err := doRequest(backendAPIURL, backendAPIToken, http.MethodPost, "/api/backend/auth/cache/flush", body)
	if err != nil {
		return err
	}
	var resp struct {
		Flushed uint32 `json:"flushed"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return fmt.Errorf("auth cache flush: %w", err)
	}
	if len(args) == 0 {
		fmt.Printf("%d cache entries flushed (full)\n", resp.Flushed)
	} else {
		fmt.Printf("%d cache entries flushed matching: %v\n", resp.Flushed, args)
	}
	return nil
}

func printAuthUsage() {
	fmt.Println(`yarctl auth <command>

Commands:
  test <user> [--mech M] [--master-user U] [-x key=value ...]
                                 try a password as a login would; the password is read from standard input
  login <user> [--mech M] [--master-user U] [-x key=value ...]
                                 the test, then the userdb lookup a session makes after it
  lookup <user|mask> ... [--field F] [-x key=value ...]
                                 the passdb's answer without a password: the scheme, never the hash
  cache flush [<user-mask> ...]  evict auth-cache entries matching the mask(s); no mask = full flush
  cache status [--reset]         the cache's hits, misses and fill; --reset zeroes the counters
  scram-verifier [--mech sha256|sha1] [--iterations N] [--password X]
                                 derive a {SCRAM-SHA-256} (default) or {SCRAM-SHA-1} verifier blob for the SQL password column


Exit codes of test, login and lookup: 77 authentication failed, 75 temporary
failure, 67 unknown user.

The cache, test, login and lookup commands go through yarilo-backend-api, which passes them to
yarilo-auth: the same URL, token and TLS flags as the backend plane.`)
}

func printAuthCacheUsage() {
	fmt.Println(`yarctl auth cache <command>

Commands:
  flush [<user-mask> ...]  evict cache entries matching the mask(s); no mask = full flush
  status [--reset]         hits, misses and fill; --reset zeroes the counters, entries stay

Mask syntax: glob with '*' (any run) and '?' (one char). Examples:
  yarctl auth cache flush                     # full flush
  yarctl auth cache flush 'alice@example.com' # exact user
  yarctl auth cache flush 'alice@*'           # all alice's domains
  yarctl auth cache flush '*@gone.example'    # whole domain`)
}
