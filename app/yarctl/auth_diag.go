package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
)

// Exit codes of the password tests, as the reference's: a failed login, a
// temporary failure, an unknown user.
const (
	exitAuthFailed  = 77
	exitTempFail    = 75
	exitUnknownUser = 67
)

// exitError is an error that ends yarctl with its own code.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

// stdin is where a password is read from; a test replaces it.
var stdin io.Reader = os.Stdin

// readPassword reads one line from standard input, prompting on standard error.
func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", errors.New("no password on standard input")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// infoFlags collects -x key=value pairs.
type infoFlags map[string]string

func (f infoFlags) String() string { return "" }
func (f infoFlags) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || k == "" {
		return fmt.Errorf("-x %q: want key=value", v)
	}
	f[k] = val
	return nil
}

// postAuth sends body to an auth route and maps the status to an exit code.
func postAuth(path string, body any, out any) error {
	resp, err := doRawRequest(backendAPIURL, backendAPIToken, http.MethodPost, path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return &exitError{exitUnknownUser, apiError(resp, data)}
	case resp.StatusCode == http.StatusServiceUnavailable:
		return &exitError{exitTempFail, apiError(resp, data)}
	case resp.StatusCode >= 400:
		return apiError(resp, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

type authVerdict struct {
	Result string      `json:"result"`
	Reason string      `json:"reason"`
	User   string      `json:"user"`
	Fields [][2]string `json:"fields"`
}

// cmdAuthTest runs `auth test` and `auth login`: a password test as a login
// makes it, with the userdb lookup after it for login.
func cmdAuthTest(route string, args []string) error {
	fs := flag.NewFlagSet("auth "+route, flag.ContinueOnError)
	mech := fs.String("mech", "PLAIN", "SASL mechanism: PLAIN, LOGIN, SCRAM-SHA-1, SCRAM-SHA-256")
	master := fs.String("master-user", "", "log in as the user with this master user's password")
	info := infoFlags{}
	fs.Var(info, "x", "login value key=value: service, local_ip, remote_ip (repeatable)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: yarctl auth %s <user> [--mech M] [--master-user U] [-x key=value ...]; the password is read from standard input", route)
	}
	pw, err := readPassword("Password: ")
	if err != nil {
		return err
	}
	var v struct {
		authVerdict
		Userdb map[string]string `json:"userdb"`
	}
	body := map[string]any{"login": fs.Arg(0), "password": pw, "mechanism": *mech, "master_user": *master, "info": map[string]string(info)}
	if err := postAuth("/api/backend/auth/"+route, body, &v); err != nil {
		return err
	}
	if v.Result != "ok" {
		fmt.Printf("passdb: %s auth failed\n", fs.Arg(0))
		if v.Reason != "" {
			fmt.Printf("reason: %s\n", v.Reason)
		}
		return &exitError{exitAuthFailed, errors.New("authentication failed")}
	}
	fmt.Printf("passdb: %s auth succeeded\n", v.User)
	printPairs("extra fields", v.Fields)
	if route == "login" {
		keys := make([]string, 0, len(v.Userdb))
		for k := range v.Userdb {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		pairs := make([][2]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, [2]string{k, v.Userdb[k]})
		}
		printPairs("userdb", pairs)
	}
	return nil
}

func printPairs(title string, pairs [][2]string) {
	if len(pairs) == 0 {
		return
	}
	fmt.Println(title + ":")
	for _, p := range pairs {
		fmt.Printf("  %s=%s\n", p[0], p[1])
	}
}

// cmdAuthLookup answers the passdb for users without a password; a name with
// `*` or `?` is a mask over the users the userdb lists.
func cmdAuthLookup(args []string) error {
	fs := flag.NewFlagSet("auth lookup", flag.ContinueOnError)
	field := fs.String("field", "", "print only this field's value, one line per user")
	info := infoFlags{}
	fs.Var(info, "x", "login value key=value: service, local_ip, remote_ip (repeatable)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: yarctl auth lookup <user|mask> ... [--field F] [-x key=value ...]")
	}
	var answers []struct {
		Login    string      `json:"login"`
		Found    bool        `json:"found"`
		Password string      `json:"password"`
		Fields   [][2]string `json:"fields"`
		Hidden   []string    `json:"hidden"`
		Error    string      `json:"error"`
	}
	if err := postAuth("/api/backend/auth/lookup", map[string]any{"logins": fs.Args(), "info": map[string]string(info)}, &answers); err != nil {
		return err
	}
	failed := false
	for _, a := range answers {
		switch {
		case a.Error != "":
			fmt.Fprintf(os.Stderr, "yarctl: %s: %s\n", a.Login, a.Error)
			failed = true
			continue
		case !a.Found:
			fmt.Fprintf(os.Stderr, "yarctl: %s: no passdb knows the user\n", a.Login)
			failed = true
			continue
		}
		pairs := append([][2]string{{"password", a.Password}}, a.Fields...)
		for _, h := range a.Hidden {
			pairs = append(pairs, [2]string{h, "(hidden)"})
		}
		if *field != "" {
			for _, p := range pairs {
				if p[0] == *field {
					fmt.Println(p[1])
				}
			}
			continue
		}
		fmt.Printf("passdb: %s\n", a.Login)
		for _, p := range pairs {
			fmt.Printf("  %s=%s\n", p[0], p[1])
		}
	}
	if failed {
		return &exitError{exitUnknownUser, errors.New("not every user was found")}
	}
	return nil
}

// cmdAuthCacheStatus prints the auth cache's counters and fill.
func cmdAuthCacheStatus(args []string) error {
	fs := flag.NewFlagSet("auth cache status", flag.ContinueOnError)
	reset := fs.Bool("reset", false, "zero the hit and miss counters after reading them; entries stay")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	var st map[string]int64
	if err := postAuth("/api/backend/auth/cache/status", map[string]any{"reset": *reset}, &st); err != nil {
		return err
	}
	for _, k := range []string{"hits", "misses", "hit_ratio_percent", "pos_entries", "neg_entries", "pos_size", "neg_size", "used_size", "max_size"} {
		fmt.Printf("%s=%d\n", k, st[k])
	}
	return nil
}
