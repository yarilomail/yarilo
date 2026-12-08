package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
)

// readPasswordLine reads one password from in: never from the command line,
// where it would stay in the shell's history and the process list.
func readPasswordLine(in io.Reader) (string, error) {
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && (err != io.EOF || line == "") {
		return "", errors.New("read the password from stdin: no line")
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", errors.New("the password is empty")
	}
	return line, nil
}

func cryptFolderKeyGenerate(args []string) error {
	fs := flag.NewFlagSet("crypt folder-key generate", flag.ContinueOnError)
	ns := fs.String("namespace", "", "the namespace (default: personal)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return errors.New("usage: yarctl backend crypt folder-key generate <user> <folder...> [--namespace NS]")
	}
	data, err := backendAPIPost("/api/backend/crypt/folder-key/generate",
		map[string]any{"user": fs.Arg(0), "namespace": *ns, "folders": fs.Args()[1:]})
	return printOutput(data, err, nil)
}

func cryptFolderKeyList(args []string) error {
	fs := flag.NewFlagSet("crypt folder-key list", flag.ContinueOnError)
	ns := fs.String("namespace", "", "the namespace (default: personal)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 1 {
		return errors.New("usage: yarctl backend crypt folder-key list <user> [folder...] [--namespace NS]")
	}
	q := url.Values{"user": {fs.Arg(0)}}
	if *ns != "" {
		q.Set("namespace", *ns)
	}
	for _, f := range fs.Args()[1:] {
		q.Add("folder", f)
	}
	data, err := backendAPIGet("/api/backend/crypt/folder-key?" + q.Encode())
	return printOutput(data, err, nil)
}

func cryptFolderKeyExport(args []string, in io.Reader) error {
	fs := flag.NewFlagSet("crypt folder-key export", flag.ContinueOnError)
	ns := fs.String("namespace", "", "the namespace (default: personal)")
	confirm := fs.Bool("confirm", false, "hand out the folder's private keys")
	pwIn := fs.Bool("password-stdin", false, "the owner's password, one line on stdin (a password-protected key)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 || !*confirm {
		return errors.New("usage: yarctl backend crypt folder-key export <user> <folder> --confirm [--password-stdin] [--namespace NS]")
	}
	req := map[string]any{"user": fs.Arg(0), "namespace": *ns, "folders": []string{fs.Arg(1)}, "confirm": true}
	if *pwIn {
		pw, err := readPasswordLine(in)
		if err != nil {
			return err
		}
		req["password"] = pw
	}
	data, err := backendAPIPost("/api/backend/crypt/folder-key/export", req)
	return printOutput(data, err, nil)
}

// cryptFolderKeyDrop removes an old folder key once no message is sealed to
// it (MAILCRYPT §14.9); the server counts again under the folder's lock.
func cryptFolderKeyDrop(args []string, in io.Reader) error {
	fs := flag.NewFlagSet("crypt folder-key drop", flag.ContinueOnError)
	ns := fs.String("namespace", "", "the namespace (default: personal)")
	confirm := fs.Bool("confirm", false, "remove the key for good")
	pwIn := fs.Bool("password-stdin", false, "the owner's password, one line on stdin (a password-protected key)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 3 || !*confirm {
		return errors.New("usage: yarctl backend crypt folder-key drop <user> <folder> <key> --confirm [--password-stdin] [--namespace NS]")
	}
	req := map[string]any{"user": fs.Arg(0), "namespace": *ns, "folders": []string{fs.Arg(1)}, "key": fs.Arg(2), "confirm": true}
	if *pwIn {
		pw, err := readPasswordLine(in)
		if err != nil {
			return err
		}
		req["password"] = pw
	}
	data, err := backendAPIPost("/api/backend/crypt/folder-key/drop", req)
	return printOutput(data, err, nil)
}

func cryptUserKeyGenerate(args []string, in io.Reader) error {
	fs := flag.NewFlagSet("crypt user-key generate", flag.ContinueOnError)
	rewrap := fs.Bool("rewrap-folders", false, "re-wrap the user's folder keys and copies to the new key")
	pwIn := fs.Bool("password-stdin", false, "under password: the password that protects the new key, one line on stdin")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: yarctl backend crypt user-key generate <user> [--rewrap-folders] [--password-stdin]")
	}
	req := map[string]any{"user": fs.Arg(0), "rewrap_folders": *rewrap}
	if *pwIn {
		pw, err := readPasswordLine(in)
		if err != nil {
			return err
		}
		req["password"] = pw
	}
	data, err := backendAPIPost("/api/backend/crypt/user-key/generate", req)
	return printOutput(data, err, nil)
}

// userKeyListAll is user-key list --all: every user's protection and the
// count per protection, so an operator sees who is left on each.
type userKeyListAll struct {
	Users  []userKeyRow   `json:"users"`
	Counts map[string]int `json:"counts"`
	Failed []string       `json:"failed,omitempty"`
}

type userKeyRow struct {
	User       string `json:"user"`
	Protection string `json:"protection"`
	Error      string `json:"error,omitempty"`
}

func cryptUserKeyList(args []string) error {
	fs := flag.NewFlagSet("crypt user-key list", flag.ContinueOnError)
	all := fs.Bool("all", false, "every user user/iterate lists, with a count per protection")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *all == (fs.NArg() == 1) || fs.NArg() > 1 {
		return errors.New("usage: yarctl backend crypt user-key list <user>|--all")
	}
	if !*all {
		data, err := backendAPIGet("/api/backend/crypt/user-key?" + url.Values{"user": {fs.Arg(0)}}.Encode())
		return printOutput(data, err, nil)
	}
	data, err := backendAPIPost("/api/backend/user/iterate", map[string]any{})
	if err != nil {
		return fmt.Errorf("list the users: %w", err)
	}
	var list struct {
		Users []string `json:"users"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("list the users: %w", err)
	}
	out := userKeyListAll{Counts: map[string]int{}}
	for _, u := range list.Users {
		row := userKeyRow{User: u}
		d, err := backendAPIGet("/api/backend/crypt/user-key?" + url.Values{"user": {u}}.Encode())
		if err == nil {
			var info struct {
				Protection string `json:"protection"`
			}
			err = json.Unmarshal(d, &info)
			row.Protection = info.Protection
		}
		if err != nil {
			row.Error = err.Error()
			out.Failed = append(out.Failed, u)
		} else {
			p := row.Protection
			if p == "" {
				p = "no_key"
			}
			out.Counts[p]++
		}
		out.Users = append(out.Users, row)
	}
	sort.Slice(out.Users, func(i, j int) bool { return out.Users[i].User < out.Users[j].User })
	b, _ := json.Marshal(out)
	if err := printOutput(b, nil, nil); err != nil {
		return err
	}
	if len(out.Failed) > 0 {
		return fmt.Errorf("%d users not read", len(out.Failed))
	}
	return nil
}

func cryptUserKeyExport(args []string, in io.Reader) error {
	fs := flag.NewFlagSet("crypt user-key export", flag.ContinueOnError)
	confirm := fs.Bool("confirm", false, "hand out the user's private key")
	pwIn := fs.Bool("password-stdin", false, "the user's password, one line on stdin (a password-protected key)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 || !*confirm {
		return errors.New("usage: yarctl backend crypt user-key export <user> --confirm [--password-stdin]")
	}
	req := map[string]any{"user": fs.Arg(0), "confirm": true}
	if *pwIn {
		pw, err := readPasswordLine(in)
		if err != nil {
			return err
		}
		req["password"] = pw
	}
	data, err := backendAPIPost("/api/backend/crypt/user-key/export", req)
	return printOutput(data, err, nil)
}

func cryptUserKeyRewrapFolders(args []string, in io.Reader) error {
	fs := flag.NewFlagSet("crypt user-key rewrap-folders", flag.ContinueOnError)
	pwIn := fs.Bool("password-stdin", false, "under password: the password that opens the old keys, one line on stdin")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: yarctl backend crypt user-key rewrap-folders <user> [--password-stdin]")
	}
	req := map[string]any{"user": fs.Arg(0)}
	if *pwIn {
		pw, err := readPasswordLine(in)
		if err != nil {
			return err
		}
		req["password"] = pw
	}
	data, err := backendAPIPost("/api/backend/crypt/user-key/rewrap-folders", req)
	return printOutput(data, err, nil)
}

func cryptUserKeyRewrap(args []string) error {
	fs := flag.NewFlagSet("crypt user-key rewrap", flag.ContinueOnError)
	all := fs.Bool("all", false, "every user user/iterate lists")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *all == (fs.NArg() == 1) || fs.NArg() > 1 {
		return errors.New("usage: yarctl backend crypt user-key rewrap <user>|--all")
	}
	users := fs.Args()
	if *all {
		data, err := backendAPIPost("/api/backend/user/iterate", map[string]any{})
		if err != nil {
			return fmt.Errorf("list the users: %w", err)
		}
		var list struct {
			Users []string `json:"users"`
		}
		if err := json.Unmarshal(data, &list); err != nil {
			return fmt.Errorf("list the users: %w", err)
		}
		users = list.Users
	}
	failed := 0
	for _, u := range users {
		data, err := backendAPIPost("/api/backend/crypt/user-key/rewrap", map[string]any{"user": u})
		if err != nil {
			failed++
			fmt.Fprintf(os.Stderr, "%s: %v\n", u, err)
			continue
		}
		if err := printOutput(data, nil, nil); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d users not re-wrapped", failed, len(users))
	}
	return nil
}
