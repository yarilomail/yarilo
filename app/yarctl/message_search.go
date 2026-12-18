package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

// searchByteField reports a field whose value is the message's bytes, sent as
// base64 and printed as they are: hdr, body, text, body.<section> and
// binary.<section>.
func searchByteField(f string) bool {
	switch f {
	case "hdr", "body", "text":
		return true
	case "body.snippet", "body.preview":
		return false
	}
	return strings.HasPrefix(f, "body.") || strings.HasPrefix(f, "binary.")
}

func messageSearch(args []string) error {
	fs := flag.NewFlagSet("mailbox message search", flag.ContinueOnError)
	ns := fs.String("namespace", "personal", "namespace slug")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return fmt.Errorf("usage: yarctl backend mailbox message search <user> <query...>")
	}
	return runMessageSearch(os.Stdout, os.Stderr, fs.Arg(0), *ns, nil, fs.Args()[1:])
}

func messageFetch(args []string) error {
	fs := flag.NewFlagSet("mailbox message fetch", flag.ContinueOnError)
	ns := fs.String("namespace", "personal", "namespace slug")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() < 3 {
		return fmt.Errorf("usage: yarctl backend mailbox message fetch <user> <fields> <query...>")
	}
	fields := strings.Fields(fs.Arg(1))
	if len(fields) == 0 {
		return fmt.Errorf("name at least one field")
	}
	return runMessageSearch(os.Stdout, os.Stderr, fs.Arg(0), *ns, fields, fs.Args()[2:])
}

// queryText joins the query's words as typed: a word the shell kept whole
// stays one word, quoted, so a folder name with a space is one name.
func queryText(words []string) string {
	out := make([]string, len(words))
	for i, w := range words {
		if w == "" || strings.ContainsAny(w, " \t\"()\\") {
			w = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(w) + `"`
		}
		out[i] = w
	}
	return strings.Join(out, " ")
}

func runMessageSearch(stdout, stderr io.Writer, user, ns string, fields, query []string) error {
	body := map[string]any{"user": user, "namespace": ns, "query": queryText(query)}
	if len(fields) > 0 {
		body["fields"] = fields
	}
	rc, err := backendAPIStream("/api/backend/message/search", body)
	if err != nil {
		return err
	}
	defer rc.Close() //nolint:errcheck
	return printSearchStream(stdout, stderr, rc, fields)
}

// printSearchStream prints each match as it comes: "mailbox-guid uid" for a
// search, "field: value" lines for a fetch, a form feed between matches. An
// error line goes to stderr, the rest still prints, and the exit says so.
func printSearchStream(stdout, stderr io.Writer, r io.Reader, fields []string) error {
	dec := json.NewDecoder(r)
	failed, first := 0, true
	for {
		var line map[string]json.RawMessage
		err := dec.Decode(&line)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the answer: %w", err)
		}
		if raw, ok := line["error"]; ok {
			failed++
			fmt.Fprintf(stderr, "yarctl: %s%s: %s\n", plainValue(line["mailbox"]), uidSuffix(line["uid"]), plainValue(raw))
			continue
		}
		if fields == nil {
			fmt.Fprintf(stdout, "%s %s\n", plainValue(line["mailbox-guid"]), plainValue(line["uid"]))
			continue
		}
		if !first {
			fmt.Fprint(stdout, "\f\n")
		}
		first = false
		for _, f := range fields {
			v := plainValue(line[f])
			if searchByteField(f) {
				b, derr := base64.StdEncoding.DecodeString(v)
				if derr != nil {
					return fmt.Errorf("field %s: %w", f, derr)
				}
				v = string(b)
			}
			if strings.Contains(v, "\n") {
				fmt.Fprintf(stdout, "%s:\n%s", f, v)
				if !strings.HasSuffix(v, "\n") {
					fmt.Fprintln(stdout)
				}
				continue
			}
			fmt.Fprintf(stdout, "%s: %s\n", f, v)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d error line(s) in the answer, printed above", failed)
	}
	return nil
}

// plainValue is a JSON value as text: a string without its quotes.
func plainValue(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func uidSuffix(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	return " uid " + string(raw)
}
