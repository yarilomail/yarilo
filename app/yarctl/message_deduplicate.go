package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func messageDeduplicate(args []string) error {
	fs := flag.NewFlagSet("mailbox message deduplicate", flag.ContinueOnError)
	ns := fs.String("namespace", "personal", "namespace slug")
	byMsgID := fs.Bool("m", false, "compare by the Message-ID header instead of the message GUID")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: yarctl backend mailbox message deduplicate <user> [-m] <query...>")
	}
	return runMessageDeduplicate(os.Stdout, os.Stderr, fs.Arg(0), *ns, *byMsgID, fs.Args()[1:])
}

func runMessageDeduplicate(stdout, stderr io.Writer, user, ns string, byMsgID bool, query []string) error {
	body := map[string]any{"user": user, "namespace": ns, "by_message_id": byMsgID, "query": queryText(query)}
	rc, err := backendAPIStream("/api/backend/message/deduplicate", body)
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck
	return printExpungeStream(stdout, stderr, rc)
}
