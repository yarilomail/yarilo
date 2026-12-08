package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"filippo.io/age"
)

func dispatchCrypt(args []string) error {
	if len(args) == 0 {
		printCryptUsage()
		return nil
	}
	switch args[0] {
	case "status":
		return cryptStart("status", args[1:])
	case "reencrypt":
		return cryptStart("reencrypt", args[1:])
	case "job":
		return cryptJob(args[1:])
	case "cancel":
		return cryptCancel(args[1:])
	case "keys":
		data, err := backendAPIGet("/api/backend/crypt/keys")
		return printOutput(data, err, printCryptKeys)
	case "keygen":
		return cryptKeygen(args[1:])
	case "user-key":
		return dispatchCryptUserKey(args[1:])
	case "folder-key":
		return dispatchCryptFolderKey(args[1:], os.Stdin)
	case "shares":
		return dispatchCryptShares(args[1:])
	default:
		return fmt.Errorf("unknown crypt command %q - available: status, reencrypt, job, cancel, keys, keygen, user-key, folder-key, shares", args[0])
	}
}

// dispatchCryptShares is crypt shares <command>.
func dispatchCryptShares(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: yarctl backend crypt shares sync <user>|--all")
	}
	switch args[0] {
	case "sync":
		return cryptStart("shares", args[1:])
	default:
		return fmt.Errorf("unknown crypt shares command %q - available: sync", args[0])
	}
}

// cryptJobPath is the route that starts a job of kind.
func cryptJobPath(kind string) string {
	if kind == "shares" {
		return "/api/backend/crypt/shares/sync"
	}
	return "/api/backend/crypt/" + kind
}

func printCryptUsage() {
	fmt.Println(`yarctl backend crypt <command>

Commands:
  status <user> [folder...] [--namespace NS] [--detach]
  status --all [--jobs N] [--public NAME]
        Count the user's messages in each folder by state: plain, current
        (sealed to exactly the keys of public_key), other_key, reference,
        no_key. Every namespace of the user with a store of its own, or
        only NS. A folder that cannot be opened is reported and the command
        exits non-zero. Runs as a job on the user's backend-api; Ctrl-C
        cancels it unless --detach.

  reencrypt <user> [folder...] [--dry-run] [--to age|plain] [--namespace NS] [--rate N] [--detach]
  reencrypt --all [--dry-run] [--to age|plain] [--jobs N] [--rate N] [--public NAME]
        Rewrite every message that is not under the current key (--to age,
        the default) or that is sealed (--to plain), one at a time: the new
        body is verified by hash before it replaces the old one. A message
        no key opens is left and counted. An mdbox store is rewritten
        whole, one shared file at a time, so folders cannot be named.
        --dry-run reports and writes nothing. --rate (default 100) bounds
        the messages rewritten a second, shared by the --jobs running at
        once. --all runs every user user/iterate lists, each on the user's
        own backend-api, then the public namespace once; the summary is
        the zero the last step of a key rotation reads.

  shares sync <user> [--detach]
  shares sync --all [--jobs N]
        Before a move from user_key: server or none to password: give every
        named reader of each of the user's folders, who has a mail key, a
        copy of the folder's keys, while the server still opens the owner's
        key. Prints the folders anyone, groups and users without a key will
        lose at the move. Under password it is refused: no owner's key is
        held there.

  job <user>
        The user's running or last finished job.

  cancel <user>
        Stop the user's job after the message in hand.

  keys
        The configured keys by their public halves: which one new mail is
        sealed to, public keys no private key opens, reference key
        fingerprints. Never a private key.

  user-key password <user> [--clear|--protect]
        Re-wrap a password-protected user key from the old login password
        to the new one, as a password change must: reads the old password,
        then the new one, a line each, from stdin, never from the command
        line. Run it when the password changes, before or with the change
        in the passdb; a change made any other way locks reading until this
        runs with the old password.
        --clear reads the old password only and rewrites the key to the
        server key (or into the METADATA dict when no server key is
        mounted): a user leaving user_key: password.
        --protect reads the new password only and rewrites a server or
        none key wrapped with it: a user entering user_key: password.
        The keys stay, so all mail keeps opening.

  user-key generate <user> [--rewrap-folders] [--password-stdin]
        Add a new user key and make it active; every old key stays, so mail
        sealed before keeps opening (under password an old key opens only
        with its own password). Under password the password that protects
        the new key comes on stdin. Each folder gets a key of the new user
        key at its next save; with --rewrap-folders every folder key and
        every copy in other owners' folders is re-wrapped to it now.

  user-key rewrap-folders <user> [--password-stdin]
        Re-wrap every folder key and copy of the user to the active user
        key, adding none: a stopped generate --rewrap-folders run again.

  user-key list <user>|--all
        Every key of the user and the active one; --all prints every user's
        active protection and a count per protection, to see who is left
        before a mode change.

  user-key export <user> --confirm [--password-stdin]
  folder-key export <user> <folder> --confirm [--password-stdin]
        Print the private key(s). Logged at INFO with the request id, never
        with key material.

  user-key rewrap <user>|--all
        Re-wrap a server-protected user key to the newest server key, after
        a server key rotation. A password-protected key is refused.

  folder-key generate <user> <folder...> [--namespace NS]
        A new active key for each folder; the old keys stay for reading.

  folder-key list <user> [folder...] [--namespace NS]
        Each folder's key ids, the active one and who holds copies.

  folder-key drop <user> <folder> <key> --confirm [--password-stdin] [--namespace NS]
        Remove an old folder key and every copy of it, once no message,
        mdbox records expunged but not yet purged included, is sealed to
        it; the server counts under the folder's lock and refuses with the
        count. The active key is never dropped. A password-protected key
        opens with the owner's password on stdin.

  keygen --type x25519|hybrid --out FILE
        Generate a key pair locally. The private key goes only into FILE,
        created with mode 0600 and refused if it exists; the public key is
        printed.`)
}

func cryptStart(kind string, args []string) error {
	fs := flag.NewFlagSet("crypt "+kind, flag.ContinueOnError)
	ns := fs.String("namespace", "", "only this namespace (default: every namespace of the user with a store of its own)")
	detach := fs.Bool("detach", false, "return once the job has started")
	dryRun := fs.Bool("dry-run", false, "report what would be done, write nothing")
	to := fs.String("to", "age", "age or plain")
	from := fs.String("from", "", "plain: seal plaintext only, the one direction user_key: password runs")
	all := fs.Bool("all", false, "every user user/iterate lists, then the public namespace")
	jobs := fs.Int("jobs", 2, "with --all: users at once")
	rate := fs.Int("rate", 100, "messages a second rewritten, shared by the jobs running at once; 0 is no bound")
	public := fs.String("public", "public", "with --all: the public namespace's slug, run once; empty skips it")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *rate < 0 || *jobs < 1 {
		return errors.New("--rate is 0 or more, --jobs 1 or more")
	}
	if kind == "shares" && *ns != "" {
		return errors.New("crypt shares sync takes the personal namespace only: public folders have no copies")
	}
	if *all {
		if kind == "shares" {
			*public = ""
		}
		if fs.NArg() > 0 || *detach || *ns != "" {
			return fmt.Errorf("usage: yarctl backend crypt %s --all [--jobs N] [--rate N] [--public NAME]: no user, folder, --namespace or --detach", kind)
		}
		base := map[string]any{}
		if kind == "reencrypt" {
			base["dry_run"], base["to"], base["from"] = *dryRun, *to, *from
		}
		return cryptAll(kind, base, *jobs, *rate, *public)
	}
	if fs.NArg() < 1 {
		return fmt.Errorf("usage: yarctl backend crypt %s <user> [folder...]", kind)
	}
	user := fs.Arg(0)
	req := map[string]any{"user": user, "namespace": *ns, "folders": fs.Args()[1:]}
	if kind == "reencrypt" {
		req["dry_run"] = *dryRun
		req["to"] = *to
		req["from"] = *from
		req["rate"] = *rate
	}
	if _, err := backendAPIPost(cryptJobPath(kind), req); err != nil {
		return err
	}
	if *detach {
		fmt.Fprintf(os.Stderr, "crypt %s for %s started; 'yarctl backend crypt job %s' reads it\n", kind, user, user)
		return nil
	}
	return cryptFollow(user, kind)
}

// cryptFollow waits for the user's job, printing progress to stderr; an
// interrupt cancels the job before returning.
func cryptFollow(user, kind string) error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	path := "/api/backend/crypt/job?user=" + url.QueryEscape(user) + "&kind=" + kind
	for {
		select {
		case <-stop:
			_, _ = backendAPIDelete(path)
			return errors.New("interrupted: the job was cancelled")
		default:
		}
		data, err := backendAPIGet(path + "&wait=2s")
		if err != nil {
			return fmt.Errorf("the job is gone (a backend-api restart loses it; rerun the command): %w", err)
		}
		var j cryptJobOut
		if err := json.Unmarshal(data, &j); err != nil {
			return err
		}
		if j.State == "running" {
			fmt.Fprintf(os.Stderr, "%s: %d messages\n", user, j.Seen)
			continue
		}
		if err := printOutput(data, nil, printCryptJob); err != nil {
			return err
		}
		return j.verdict()
	}
}

func cryptJob(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: yarctl backend crypt job <user>")
	}
	data, err := backendAPIGet("/api/backend/crypt/job?user=" + url.QueryEscape(args[0]))
	return printOutput(data, err, printCryptJob)
}

func cryptCancel(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: yarctl backend crypt cancel <user>")
	}
	data, err := backendAPIDelete("/api/backend/crypt/job?user=" + url.QueryEscape(args[0]))
	return printOutput(data, err, printCryptJob)
}

func backendAPIDelete(path string) ([]byte, error) {
	base, err := backendBaseForUser(resolveBackendUser(path, nil))
	if err != nil {
		return nil, err
	}
	return doRequest(base, backendAPIToken, http.MethodDelete, path, nil)
}

type cryptJobOut struct {
	Kind    string `json:"kind"`
	User    string `json:"user"`
	State   string `json:"state"`
	Error   string `json:"error"`
	Seen    int    `json:"seen"`
	Folders []struct {
		Namespace string         `json:"namespace"`
		Folder    string         `json:"folder"`
		States    map[string]int `json:"states"`
		Failed    int            `json:"failed"`
		Error     string         `json:"error"`
	} `json:"folders"`
	Totals        map[string]int `json:"totals"`
	WouldRewrite  int            `json:"would_rewrite"`
	Rewritten     int            `json:"rewritten"`
	Skipped       int            `json:"skipped"`
	DryRun        bool           `json:"dry_run"`
	NoKey         int            `json:"no_key"`
	Failed        int            `json:"failed"`
	FoldersFailed int            `json:"folders_failed"`
	Synced        int            `json:"synced"`
	Losing        []struct {
		Namespace string `json:"namespace"`
		Folder    string `json:"folder"`
		Grantee   string `json:"grantee"`
		Kind      string `json:"kind"`
	} `json:"losing"`
}

// verdict is the exit status: a failed or cancelled job, or a message that
// could not be read, is not a success.
func (j cryptJobOut) verdict() error {
	switch {
	case j.State == "failed":
		return fmt.Errorf("crypt %s for %s failed: %s", j.Kind, j.User, j.Error)
	case j.State == "cancelled":
		return fmt.Errorf("crypt %s for %s was cancelled", j.Kind, j.User)
	case j.FoldersFailed > 0:
		return fmt.Errorf("crypt %s for %s: %d folders could not be opened, their messages are not counted", j.Kind, j.User, j.FoldersFailed)
	case j.Failed > 0:
		return fmt.Errorf("crypt %s for %s: %d messages failed and were left as they were (named in the backend-api log)", j.Kind, j.User, j.Failed)
	}
	return nil
}

var cryptStates = []string{"plain", "current", "other_key", "reference", "no_key"}

func printCryptJob(data []byte) error {
	var j cryptJobOut
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	if j.Kind == "shares" {
		return printSharesJob(j)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "NAMESPACE\tFOLDER\t%s\tFAILED\n", strings.ToUpper(strings.Join(cryptStates, "\t")))
	row := func(ns, name string, st map[string]int, failed int, ferr string) {
		if ferr != "" {
			fmt.Fprintf(tw, "%s\t%s\tnot opened: %s\n", ns, name, ferr)
			return
		}
		cells := make([]string, len(cryptStates))
		for i, s := range cryptStates {
			cells[i] = fmt.Sprint(st[s])
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", ns, name, strings.Join(cells, "\t"), failed)
	}
	for _, f := range j.Folders {
		row(f.Namespace, f.Folder, f.States, f.Failed, f.Error)
	}
	row("", "TOTAL", j.Totals, j.Failed, "")
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Printf("\n%s %s for %s: %s, %d messages", j.Kind, "job", j.User, j.State, j.Seen)
	switch {
	case j.Kind == "reencrypt" && j.DryRun:
		fmt.Printf(", would rewrite %d, no key %d", j.WouldRewrite, j.NoKey)
	case j.Kind == "reencrypt":
		fmt.Printf(", rewritten %d, expunged meanwhile %d, no key %d", j.Rewritten, j.Skipped, j.NoKey)
	}
	if j.Error != "" {
		fmt.Printf(", error: %s", j.Error)
	}
	fmt.Println()
	return nil
}

// printSharesJob prints a shares sync: the folders a reader will lose at the
// move to password, then the counts.
func printSharesJob(j cryptJobOut) error {
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FOLDER\tREADER\tKIND\tAT THE MOVE")
	for _, l := range j.Losing {
		fmt.Fprintf(tw, "%s\t%s\t%s\tloses the folder\n", l.Folder, l.Grantee, l.Kind)
	}
	for _, f := range j.Folders {
		if f.Error != "" {
			fmt.Fprintf(tw, "%s\t\t\tnot synced: %s\n", f.Folder, f.Error)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Printf("\nshares sync for %s: %s, %d folders, %d synced, %d readers lose a folder, %d folders failed", j.User, j.State, j.Seen, j.Synced, len(j.Losing), j.FoldersFailed)
	if j.Error != "" {
		fmt.Printf(", error: %s", j.Error)
	}
	fmt.Println()
	return nil
}

func printCryptKeys(data []byte) error {
	var r struct {
		Identities []struct {
			Recipient string `json:"recipient"`
			Type      string `json:"type"`
			Current   bool   `json:"current"`
		} `json:"identities"`
		WriteOnly     []string `json:"write_only"`
		ReferenceKeys []string `json:"reference_keys"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tTYPE\tNEW MAIL")
	for _, k := range r.Identities {
		mark := ""
		if k.Current {
			mark = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", k.Recipient, k.Type, mark)
	}
	for _, k := range r.WriteOnly {
		fmt.Fprintf(tw, "%s\t-\tyes, but no private key opens it\n", k)
	}
	for _, k := range r.ReferenceKeys {
		fmt.Fprintf(tw, "reference sha256:%s\treference\t\n", k)
	}
	return tw.Flush()
}

// cryptKeygen writes the private key to a new file only; nothing secret
// reaches stdout, stderr or a log.
func cryptKeygen(args []string) error {
	fs := flag.NewFlagSet("crypt keygen", flag.ContinueOnError)
	typ := fs.String("type", "", "x25519 or hybrid")
	out := fs.String("out", "", "file for the private key, created 0600, never overwritten")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("usage: yarctl backend crypt keygen --type x25519|hybrid --out FILE")
	}
	var secret, public string
	switch *typ {
	case "x25519":
		id, err := age.GenerateX25519Identity()
		if err != nil {
			return err
		}
		secret, public = id.String(), id.Recipient().String()
	case "hybrid":
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			return err
		}
		secret, public = id.String(), id.Recipient().String()
	default:
		return fmt.Errorf("type: %q is neither x25519 nor hybrid", *typ)
	}
	if err := writeKeyFile(*out, fmt.Sprintf("# created: %s\n# public key: %s\n%s\n",
		time.Now().UTC().Format(time.RFC3339), public, secret)); err != nil {
		return err
	}
	fmt.Println(public)
	return nil
}

func writeKeyFile(path, content string) error {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("keygen: %w", err)
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("keygen: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("keygen: %w", err)
	}
	return f.Close()
}

// dispatchCryptUserKey runs the user key commands; the usage text is
// printCryptUsage's.
func dispatchCryptUserKey(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: yarctl backend crypt user-key password|generate|list|export|rewrap ...")
	}
	switch args[0] {
	case "password":
		return cryptUserKeyPassword(args[1:], os.Stdin)
	case "generate":
		return cryptUserKeyGenerate(args[1:], os.Stdin)
	case "list":
		return cryptUserKeyList(args[1:])
	case "export":
		return cryptUserKeyExport(args[1:], os.Stdin)
	case "rewrap":
		return cryptUserKeyRewrap(args[1:])
	case "rewrap-folders":
		return cryptUserKeyRewrapFolders(args[1:], os.Stdin)
	default:
		return fmt.Errorf("unknown crypt user-key command %q - available: password, generate, list, export, rewrap, rewrap-folders", args[0])
	}
}

func dispatchCryptFolderKey(args []string, in io.Reader) error {
	if len(args) == 0 {
		return errors.New("usage: yarctl backend crypt folder-key generate|list|export|drop ...")
	}
	switch args[0] {
	case "generate":
		return cryptFolderKeyGenerate(args[1:])
	case "list":
		return cryptFolderKeyList(args[1:])
	case "export":
		return cryptFolderKeyExport(args[1:], in)
	case "drop":
		return cryptFolderKeyDrop(args[1:], in)
	default:
		return fmt.Errorf("unknown crypt folder-key command %q - available: generate, list, export, drop", args[0])
	}
}

// cryptUserKeyPassword sends POST /crypt/user-key/password with the
// passwords read from in, one line each: a password never travels as an
// argument, where the process list and the shell history would keep it.
// Without a flag it reads the old and the new password; --clear the old one,
// --protect the new one (MAILCRYPT §14.8).
func cryptUserKeyPassword(args []string, in io.Reader) error {
	usage := errors.New("usage: yarctl backend crypt user-key password <user> [--clear|--protect] (the passwords on stdin, a line each: old and new; --clear the old; --protect the new)")
	var user, form string
	for _, a := range args {
		switch {
		case a == "--clear" || a == "--protect":
			if form != "" {
				return usage
			}
			form = a
		case strings.HasPrefix(a, "-") || user != "":
			return usage
		default:
			user = a
		}
	}
	if user == "" {
		return usage
	}
	rd := bufio.NewReader(in)
	readLine := func(what string) (string, error) {
		line, err := rd.ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			return "", fmt.Errorf("read the %s password from stdin: no line", what)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return "", fmt.Errorf("the %s password is empty", what)
		}
		return line, nil
	}
	body := map[string]any{"user": user}
	done := "the user key now opens with the new password"
	if form != "--protect" {
		old, err := readLine("old")
		if err != nil {
			return err
		}
		body["old"] = old
	}
	switch form {
	case "--clear":
		body["clear"] = true
		done = "the user key is no longer wrapped by a password"
	default:
		new, err := readLine("new")
		if err != nil {
			return err
		}
		body["new"] = new
		if form == "--protect" {
			done = "the user key is now wrapped by the password"
		}
	}
	if _, err := backendAPIPost("/api/backend/crypt/user-key/password", body); err != nil {
		return err
	}
	fmt.Printf("%s: %s\n", user, done)
	return nil
}
