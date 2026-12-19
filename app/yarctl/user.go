package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"sort"
	"strings"
)

func dispatchUser(args []string) error {
	if len(args) == 0 {
		printUserUsage()
		return nil
	}
	switch args[0] {
	case "info":
		return userInfo(args[1:])
	case "create":
		return userCreate(args[1:])
	case "welcome":
		return userWelcome(args[1:])
	case "usage":
		return userUsage(args[1:])
	case "iterate", "list":
		return userIterate(args[1:])
	default:
		// Treat bare email-like argument as an implicit "info <user>".
		if looksLikeUser(args[0]) {
			return userInfo(args)
		}
		return fmt.Errorf("unknown user command %q - available: info, create, welcome, usage, iterate", args[0])
	}
}

// looksLikeUser reports whether s is a username rather than a subcommand (contains "@").
func looksLikeUser(s string) bool {
	for _, c := range s {
		if c == '@' {
			return true
		}
	}
	return false
}

func printUserUsage() {
	fmt.Println(`yarctl backend user <command>

Commands:
  info     <user>  - username, resolved home, configured namespaces,
                     and (when yarilo-auth is wired into
                     backend_api.auth_master_addr) the userdb block
                     plus userdb_status ("ok" / "not_found" / "error").
  create   <user>  - the mailbox structure of a user the userdb knows:
                     the storage tree and the INBOX index entry. Fails
                     when INBOX is already there.
  welcome  <user>  - the welcome message into INBOX, once per user.
                     Needs the structure; the text comes from
                     welcome.welcome_message_file.
  usage    <user>  - per-folder message + byte totals across every namespace.
  iterate  (alias: list) - every username yarilo-auth's userdb backend can
                     enumerate. Requires backend_api.auth_master_addr
                     to be configured; 503 otherwise.`)
}

func userInfo(args []string) error {
	fs := flag.NewFlagSet("user info", flag.ContinueOnError)
	field := fs.String("field", "", "print only this field's value, one line per user")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: yarctl backend user info <user|mask> ... [--field F]")
	}
	users, err := expandUserMasks(fs.Args())
	if err != nil {
		return err
	}
	for i, u := range users {
		data, err := backendAPIPost("/api/backend/user/info", map[string]any{"user": u})
		if *field != "" {
			if err != nil {
				return fmt.Errorf("%s: %w", u, err)
			}
			v, ok := userInfoField(data, *field)
			if !ok {
				return fmt.Errorf("%s: no field %q", u, *field)
			}
			fmt.Println(v)
			continue
		}
		if i > 0 {
			fmt.Println()
		}
		if err := printOutput(data, err, humanUserInfo); err != nil {
			return fmt.Errorf("%s: %w", u, err)
		}
	}
	return nil
}

// expandUserMasks replaces each name with `*` or `?` by the users the userdb
// lists that match it; a userdb that cannot list is the error.
func expandUserMasks(names []string) ([]string, error) {
	var listed []string
	var out []string
	for _, n := range names {
		if !strings.ContainsAny(n, "*?") {
			out = append(out, n)
			continue
		}
		if listed == nil {
			data, err := backendAPIPost("/api/backend/user/iterate", map[string]any{})
			if err != nil {
				return nil, fmt.Errorf("mask %q: the userdb cannot list its users: %w", n, err)
			}
			var r struct {
				Users []string `json:"users"`
			}
			if err := json.Unmarshal(data, &r); err != nil {
				return nil, err
			}
			listed = append([]string{}, r.Users...)
		}
		for _, u := range listed {
			if globMatch(n, u) {
				out = append(out, u)
			}
		}
	}
	return out, nil
}

// globMatch is the user mask: `*` any run, `?` one character.
func globMatch(pattern, s string) bool {
	for len(pattern) > 0 {
		switch pattern[0] {
		case '*':
			for i := len(s); i >= 0; i-- {
				if globMatch(pattern[1:], s[i:]) {
					return true
				}
			}
			return false
		case '?':
			if s == "" {
				return false
			}
			pattern, s = pattern[1:], s[1:]
		default:
			if s == "" || s[0] != pattern[0] {
				return false
			}
			pattern, s = pattern[1:], s[1:]
		}
	}
	return s == ""
}

// userInfoField is one field of a user/info answer: a top-level one, or one
// of the userdb's.
func userInfoField(data []byte, name string) (string, bool) {
	var r map[string]json.RawMessage
	if json.Unmarshal(data, &r) != nil {
		return "", false
	}
	raw, ok := r[name]
	if !ok {
		var ud map[string]json.RawMessage
		if json.Unmarshal(r["userdb"], &ud) != nil {
			return "", false
		}
		if raw, ok = ud[name]; !ok {
			return "", false
		}
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str, true
	}
	return string(raw), true
}

func userCreate(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: yarctl backend user create <user>")
	}
	data, err := backendAPIPost("/api/backend/user/create", map[string]any{"user": args[0]})
	return printOutput(data, err, func([]byte) error {
		fmt.Printf("created the mailbox structure of %s\n", args[0])
		return nil
	})
}

func humanUserInfo(data []byte) error {
	var r struct {
		Username   string `json:"username"`
		Home       string `json:"home"`
		MailPath   string `json:"mail_path"`
		MailInbox  string `json:"mail_inbox_path"`
		Namespaces []struct {
			Name     string `json:"name"`
			Type     string `json:"type"`
			Prefix   string `json:"prefix"`
			Home     string `json:"home"`
			Location string `json:"location"`
			Exists   bool   `json:"exists"`
		} `json:"namespaces"`
		Userdb map[string]json.RawMessage `json:"userdb"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	fmt.Printf("%-16s %s\n", "Username:", r.Username)
	fmt.Printf("%-16s %s\n", "Home:", r.Home)
	fmt.Printf("%-16s %s\n", "Mail path:", r.MailPath)
	fmt.Printf("%-16s %s\n", "Mail inbox:", r.MailInbox)
	if len(r.Namespaces) > 0 {
		fmt.Println("\nNamespaces:")
		for _, ns := range r.Namespaces {
			exists := ""
			if ns.Exists {
				exists = " [exists]"
			} else {
				exists = " [missing]"
			}
			home := ns.Home
			if home == "" {
				home = ns.Location
			}
			fmt.Printf("  %-10s %-8s %s%s\n", ns.Name, ns.Type, home, exists)
		}
	}
	if len(r.Userdb) > 0 {
		fmt.Println("\nUserdb:")
		keys := make([]string, 0, len(r.Userdb))
		for k := range r.Userdb {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-30s %s\n", k, r.Userdb[k])
		}
	}
	return nil
}

func userUsage(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: yarctl backend user usage <user>")
	}
	data, err := backendAPIPost("/api/backend/user/usage", map[string]any{"user": args[0]})
	return printOutput(data, err, humanUserUsage)
}

func humanUserUsage(data []byte) error {
	var r struct {
		Folders []struct {
			Namespace string `json:"namespace"`
			Folder    string `json:"folder"`
			Messages  uint32 `json:"messages"`
			SizeBytes uint64 `json:"size_bytes"`
		} `json:"folders"`
		TotalMessages  uint32 `json:"total_messages"`
		TotalSizeBytes uint64 `json:"total_size_bytes"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	fmt.Printf("%-12s  %-30s  %10s  %12s\n", "Namespace", "Folder", "Messages", "Size")
	for _, f := range r.Folders {
		fmt.Printf("%-12s  %-30s  %10s  %12s\n",
			f.Namespace, f.Folder,
			formatCount(int64(f.Messages)),
			formatBytes(int64(f.SizeBytes)),
		)
	}
	fmt.Printf("%s\n", "────────────────────────────────────────────────────────────")
	fmt.Printf("%-12s  %-30s  %10s  %12s\n",
		"", "Total",
		formatCount(int64(r.TotalMessages)),
		formatBytes(int64(r.TotalSizeBytes)),
	)
	return nil
}

func userIterate(_ []string) error {
	data, err := backendAPIPost("/api/backend/user/iterate", map[string]any{})
	return printOutput(data, err, humanUserIterate)
}

func humanUserIterate(data []byte) error {
	var r struct {
		Users []string `json:"users"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	for _, u := range r.Users {
		fmt.Println(u)
	}
	return nil
}
