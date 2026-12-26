package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
)

func dispatchMailbox(args []string) error {
	if len(args) == 0 {
		printMailboxUsage()
		return nil
	}
	// A wrong subcommand exits non-zero: a script around yarctl reads the exit
	// code, and printing usage while reporting success is how a typo passes
	// for a run.
	if args[0] != "message" {
		return fmt.Errorf("unknown mailbox command %q - available: message", args[0])
	}
	rest := args[1:]
	if len(rest) >= 1 {
		switch rest[0] {
		case "save":
			return messageSave(rest[1:])
		case "search":
			return messageSearch(rest[1:])
		case "fetch":
			return messageFetch(rest[1:])
		case "expunge":
			return messageExpunge(rest[1:])
		case "copy":
			return messageCopy(rest[1:])
		case "move":
			return messageMove(rest[1:])
		case "flags":
			return messageFlags(rest[1:])
		case "deduplicate":
			return messageDeduplicate(rest[1:])
		}
	}
	if len(rest) < 2 || rest[0] != "get" {
		printMailboxUsage()
		return fmt.Errorf("usage: yarctl backend mailbox message get <mime|raw> ... | save <user> <file|-> | search <user> <query...> | fetch <user> <fields> <query...> | expunge <user> [-d] <query...> | copy|move <user> <destination> [--source-user U] <query...> | flags add|remove|replace <user> \"<flags>\" <query...> | deduplicate <user> [-m] <query...>")
	}
	rest = rest[1:]
	switch rest[0] {
	case "mime", "raw":
		return messageGet(rest[0], rest[1:])
	default:
		return fmt.Errorf("unknown form %q - available: mime, raw", rest[0])
	}
}

func printMailboxUsage() {
	fmt.Println(`yarctl backend mailbox message get <form> <user> <folder> --uid N | --guid G

  mime   headers as written and each part's headers, part bodies elided
  raw    the message byte for byte

Reads nothing else: no flag is set, no counter moves. Every call is
recorded on the backend, since this returns the content of a mailbox.

yarctl backend mailbox message save <user> [--folder F] [--received T]
        [--guid G] [--uid N] <file|->

  Stores the message in the file, or read from standard input, as a
  delivery stores it: quota, index, FTS and threads see it. INBOX and
  the namespace's configured mailboxes (auto = create or subscribe) are
  made when missing, as a delivery makes them; another missing folder
  fails. No Sieve runs.

yarctl backend mailbox message search <user> <query...>
yarctl backend mailbox message fetch <user> <fields> <query...>

  Every message of the user's folders the query matches: search prints
  "mailbox-guid uid" per match, fetch the named fields ("uid flags hdr",
  one argument). The query is IMAP SEARCH plus MAILBOX, MAILBOX-GUID, GUID,
  SAVEDBEFORE/SAVEDON/SAVEDSINCE, SAVEDATESUPPORTED and OLDESTONLY; dates
  also as 2026-12-01, a unix time or 30d, sizes as 10k or 5M. An OR
  anywhere in a list makes the list an OR. Errors go to stderr and exit
  non-zero; the matches before and after them still print.

yarctl backend mailbox message expunge <user> [-d] <query...>

  Expunges every message the query matches, whatever its flags, a folder
  at a time, and prints each folder as it is done. Every branch of the
  query must name a folder (MAILBOX or MAILBOX-GUID) and something besides
  the folder: ALL takes a folder's every message. -d also deletes and
  unsubscribes a folder left empty; INBOX is never deleted.

yarctl backend mailbox message copy <user> <destination> [--source-user U] <query...>
yarctl backend mailbox message move <user> <destination> [--source-user U] <query...>

  Copies or moves every message the query matches into the user's
  destination folder, and prints each source folder as it is done. The
  messages keep their flags, keywords, received date and GUID. The
  destination must exist, unless it is INBOX or a configured mailbox,
  which is made. --source-user takes them from another user's folders.
  The destination is never one of its own user's sources. A move is
  held to the rules of expunge: every branch names a folder and
  something besides it.

yarctl backend mailbox message flags add|remove|replace <user> "<flags>" <query...>

  Adds, removes or replaces flags and keywords on every message the query
  matches, one change per folder as one STORE over its matches, and
  prints each folder as it is done. The flags are one argument, split on
  spaces: a word starting with a backslash is a system flag, any other a
  keyword. replace with no keywords clears them. \Recent is refused.

yarctl backend mailbox message deduplicate <user> [-m] <query...>

  Expunges the later copies of a message among the query's matches,
  within each folder: the first in UID order stays. Copies are the same
  message GUID, or with -m the same Message-ID header; a message with
  none is kept. Folders are not compared with each other.`)
}

func messageSave(args []string) error {
	fs := flag.NewFlagSet("mailbox message save", flag.ContinueOnError)
	folder := fs.String("folder", "INBOX", "folder to save into")
	received := fs.String("received", "", "INTERNALDATE, RFC 3339; empty is now")
	guid := fs.String("guid", "", "message GUID to keep, 32 hex characters")
	uid := fs.Uint("uid", 0, "UID to ask for; one below the folder's next is replaced by it")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return fmt.Errorf("usage: yarctl backend mailbox message save <user> [--folder F] [--received T] [--guid G] [--uid N] <file|->")
	}
	f, size, cleanup, err := messageSource(fs.Arg(1))
	if err != nil {
		return err
	}
	defer cleanup()
	q := url.Values{"user": {fs.Arg(0)}, "folder": {*folder}}
	if *received != "" {
		q.Set("received", *received)
	}
	if *guid != "" {
		q.Set("guid", *guid)
	}
	if *uid != 0 {
		q.Set("uid", strconv.FormatUint(uint64(*uid), 10))
	}
	data, err := backendAPIPost("/api/backend/message/save?"+q.Encode(), rawBody{r: f, size: size})
	return printOutput(data, err, func(b []byte) error {
		var r struct {
			UID  uint32 `json:"uid"`
			GUID string `json:"guid"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return err
		}
		fmt.Printf("saved uid %d guid %s in %s\n", r.UID, r.GUID, *folder)
		return nil
	})
}

// messageSource opens the message to send and says its size: the server needs
// the size first, so standard input is spooled to a temporary file.
func messageSource(name string) (*os.File, int64, func(), error) {
	if name != "-" {
		f, err := os.Open(name)
		if err != nil {
			return nil, 0, func() {}, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close() //nolint:errcheck
			return nil, 0, func() {}, err
		}
		return f, st.Size(), func() { f.Close() }, nil //nolint:errcheck
	}
	f, err := os.CreateTemp("", "yarctl-message-*")
	if err != nil {
		return nil, 0, func() {}, err
	}
	cleanup := func() { f.Close(); os.Remove(f.Name()) } //nolint:errcheck
	size, err := io.Copy(f, os.Stdin)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		cleanup()
		return nil, 0, func() {}, err
	}
	return f, size, cleanup, nil
}

func messageGet(mode string, args []string) error {
	fs := flag.NewFlagSet("mailbox message get "+mode, flag.ContinueOnError)
	ns := fs.String("namespace", "personal", "namespace slug")
	uid := fs.Uint("uid", 0, "message UID within the folder")
	guid := fs.String("guid", "", "message GUID (as reported in logs)")
	out := fs.String("out", "", "write to this file instead of stdout")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: yarctl backend mailbox message get %s <user> <folder> --uid N | --guid G", mode)
	}
	// Exactly one way to name the message: two would leave the server to guess
	// which the caller meant, and the wrong message is worse than an error.
	if (*uid == 0) == (*guid == "") {
		return fmt.Errorf("name the message by exactly one of --uid or --guid")
	}

	body := map[string]any{
		"user":      fs.Arg(0),
		"folder":    fs.Arg(1),
		"namespace": *ns,
		"mode":      mode,
	}
	if *uid != 0 {
		body["uid"] = *uid
	} else {
		body["guid"] = *guid
	}

	rc, err := backendAPIStream("/api/backend/message/get", body)
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck

	dst := io.Writer(os.Stdout)
	if *out != "" {
		f, ferr := os.Create(*out)
		if ferr != nil {
			return fmt.Errorf("create %s: %w", *out, ferr)
		}
		defer f.Close() //nolint:errcheck
		dst = f
	}
	// Streamed, never buffered: a message is as large as somebody sent it, and
	// this is the tool reached for when one of them is the problem.
	n, cerr := io.Copy(dst, rc)
	if cerr != nil {
		return fmt.Errorf("read message: %w", cerr)
	}
	if *out != "" {
		fmt.Fprintf(os.Stderr, "wrote %s bytes to %s\n", strconv.FormatInt(n, 10), *out)
	}
	return nil
}
