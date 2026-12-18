package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

func messageExpunge(args []string) error {
	fs := flag.NewFlagSet("mailbox message expunge", flag.ContinueOnError)
	ns := fs.String("namespace", "personal", "namespace slug")
	del := fs.Bool("d", false, "delete and unsubscribe a folder the expunge leaves empty (never INBOX)")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: yarctl backend mailbox message expunge <user> [-d] <query...>")
	}
	return runMessageExpunge(os.Stdout, os.Stderr, fs.Arg(0), *ns, *del, fs.Args()[1:])
}

func runMessageExpunge(stdout, stderr io.Writer, user, ns string, deleteEmpty bool, query []string) error {
	body := map[string]any{"user": user, "namespace": ns, "query": queryText(query), "delete_empty_folder": deleteEmpty}
	rc, err := backendAPIStream("/api/backend/message/expunge", body)
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck
	return printExpungeStream(stdout, stderr, rc)
}

// expungeLine is one folder of the answer.
type expungeLine struct {
	Mailbox  string `json:"mailbox"`
	GUID     string `json:"mailbox-guid"`
	Expunged int    `json:"expunged"`
	Failed   int    `json:"failed"`
	Deleted  bool   `json:"deleted"`
	Error    string `json:"error"`
}

// printExpungeStream prints each folder as it is done; a folder that failed,
// whole or in part, goes to stderr and the exit says so.
func printExpungeStream(stdout, stderr io.Writer, r io.Reader) error {
	dec := json.NewDecoder(r)
	bad := 0
	for {
		var l expungeLine
		err := dec.Decode(&l)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the answer: %w", err)
		}
		if l.GUID != "" {
			tail := ""
			if l.Deleted {
				tail = ", folder deleted"
			}
			fmt.Fprintf(stdout, "%s: %d expunged%s\n", l.Mailbox, l.Expunged, tail)
		}
		if l.Failed > 0 {
			bad++
			fmt.Fprintf(stderr, "yarctl: %s: %d message(s) not expunged\n", l.Mailbox, l.Failed)
		}
		if l.Error != "" {
			bad++
			fmt.Fprintf(stderr, "yarctl: %s: %s\n", l.Mailbox, l.Error)
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d folder(s) failed, printed above", bad)
	}
	return nil
}
