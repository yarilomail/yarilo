package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

func messageFlags(args []string) error {
	fs := flag.NewFlagSet("mailbox message flags", flag.ContinueOnError)
	ns := fs.String("namespace", "personal", "namespace slug")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 4 {
		return fmt.Errorf(`usage: yarctl backend mailbox message flags add|remove|replace <user> "<flags>" <query...>`)
	}
	return runMessageFlags(os.Stdout, os.Stderr, fs.Arg(0), fs.Arg(1), *ns, fs.Arg(2), fs.Args()[3:])
}

// runMessageFlags sends the flags as one argument split on spaces, as the
// reference's positional form takes them.
func runMessageFlags(stdout, stderr io.Writer, op, user, ns, flags string, query []string) error {
	list := strings.Fields(flags)
	if list == nil {
		list = []string{}
	}
	body := map[string]any{"user": user, "namespace": ns, "op": op, "flags": list, "query": queryText(query)}
	rc, err := backendAPIStream("/api/backend/message/flags", body)
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck
	return printFlagsStream(stdout, stderr, rc)
}

// flagsLine is one folder of the answer.
type flagsLine struct {
	Mailbox string `json:"mailbox"`
	GUID    string `json:"mailbox-guid"`
	Changed int    `json:"changed"`
	Error   string `json:"error"`
}

// printFlagsStream prints each folder as it is done; a folder that failed goes
// to stderr and the exit says so.
func printFlagsStream(stdout, stderr io.Writer, r io.Reader) error {
	dec := json.NewDecoder(r)
	bad := 0
	for {
		var l flagsLine
		err := dec.Decode(&l)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the answer: %w", err)
		}
		if l.Error != "" {
			bad++
			fmt.Fprintf(stderr, "yarctl: %s: %s\n", l.Mailbox, l.Error)
			continue
		}
		fmt.Fprintf(stdout, "%s: %d changed\n", l.Mailbox, l.Changed)
	}
	if bad > 0 {
		return fmt.Errorf("%d folder(s) failed, printed above", bad)
	}
	return nil
}
