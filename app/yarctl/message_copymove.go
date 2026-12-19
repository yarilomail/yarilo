package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

func messageCopy(args []string) error { return messageCopyMove("copy", args) }

func messageMove(args []string) error { return messageCopyMove("move", args) }

func messageCopyMove(verb string, args []string) error {
	fs := flag.NewFlagSet("mailbox message "+verb, flag.ContinueOnError)
	ns := fs.String("namespace", "personal", "namespace slug")
	source := fs.String("source-user", "", "take the messages from this user's folders; empty is <user>'s own")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 3 {
		return fmt.Errorf("usage: yarctl backend mailbox message %s <user> <destination> [--source-user U] <query...>", verb)
	}
	return runMessageCopyMove(os.Stdout, os.Stderr, verb, fs.Arg(0), *ns, fs.Arg(1), *source, fs.Args()[2:])
}

func runMessageCopyMove(stdout, stderr io.Writer, verb, user, ns, dest, source string, query []string) error {
	body := map[string]any{"user": user, "namespace": ns, "destination": dest, "source_user": source, "query": queryText(query)}
	rc, err := backendAPIStream("/api/backend/message/"+verb, body)
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck
	return printCopyMoveStream(stdout, stderr, verb, rc)
}

// copyMoveLine is one source folder of the answer.
type copyMoveLine struct {
	Mailbox string `json:"mailbox"`
	GUID    string `json:"mailbox-guid"`
	Copied  int    `json:"copied"`
	Moved   int    `json:"moved"`
	Failed  int    `json:"failed"`
	Error   string `json:"error"`
}

// printCopyMoveStream prints each source folder as it is done; a folder that
// failed, whole or in part, goes to stderr and the exit says so.
func printCopyMoveStream(stdout, stderr io.Writer, verb string, r io.Reader) error {
	dec := json.NewDecoder(r)
	bad := 0
	for {
		var l copyMoveLine
		err := dec.Decode(&l)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the answer: %w", err)
		}
		if l.GUID != "" {
			n, done := l.Copied, "copied"
			if verb == "move" {
				n, done = l.Moved, "moved"
			}
			fmt.Fprintf(stdout, "%s: %d %s\n", l.Mailbox, n, done)
		}
		switch {
		case l.Error != "":
			bad++
			fmt.Fprintf(stderr, "yarctl: %s: %s\n", l.Mailbox, l.Error)
		case l.Failed > 0:
			bad++
			fmt.Fprintf(stderr, "yarctl: %s: %d message(s) not %s\n", l.Mailbox, l.Failed, map[string]string{"copy": "copied", "move": "moved"}[verb])
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d folder(s) failed, printed above", bad)
	}
	return nil
}
