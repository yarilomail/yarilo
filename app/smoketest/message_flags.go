package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const messageFlagsCheck = "imap message/flags through the backend API sets a keyword IMAP then reads"

// flagsFolder is the row's own folder, deleted whole after it.
const flagsFolder = "YariloSmokeFlags"

// flagsKeyword is the keyword the row sets.
const flagsKeyword = "$YariloSmoke"

// checkMessageFlags appends a message by IMAP, adds a keyword to it through
// the backend API's message/flags by folder and Message-ID, and reads its
// flags back by IMAP FETCH.
func checkMessageFlags(user, pass string) error {
	id := fmt.Sprintf("<flags.%d@smoke.test>", time.Now().UnixNano())
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	if _, err := c.cmd(fmt.Sprintf("CREATE %q", flagsFolder)); err != nil &&
		!strings.Contains(strings.ToUpper(err.Error()), "ALREADYEXISTS") {
		return fmt.Errorf("CREATE %q: %w", flagsFolder, err)
	}
	err = flagsRow(c, user, id)
	if _, cerr := c.cmd("CLOSE"); cerr != nil && err == nil {
		err = fmt.Errorf("CLOSE: %w", cerr)
	}
	if derr := c.cleanupAfterCheck(flagsFolder, nil); derr != nil && err == nil {
		err = fmt.Errorf("cleanup: %w", derr)
	}
	return err
}

func flagsRow(c *imapClient, user, id string) error {
	if err := c.append(flagsFolder, "From: smoke@smoke.test\r\nSubject: smoke flags\r\nMessage-ID: "+id+"\r\n\r\nflags row\r\n"); err != nil {
		return fmt.Errorf("APPEND to %s: %w", flagsFolder, err)
	}
	base, err := welcomeBackend(user)
	if err != nil {
		return err
	}
	code, body, err := adminPostJSON(base, "/api/backend/message/flags", map[string]any{
		"user": user, "op": "add", "flags": []string{flagsKeyword},
		"query": fmt.Sprintf("MAILBOX %s HEADER Message-ID %q", flagsFolder, id),
	})
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("message/flags %s: HTTP %d %s %v", user, code, body, err)
	}
	if err := flagsAnswered(body); err != nil {
		return err
	}
	if _, err := c.selectFolder(flagsFolder); err != nil {
		return fmt.Errorf("SELECT %s: %w", flagsFolder, err)
	}
	uids, err := c.uidSearch(fmt.Sprintf("HEADER Message-Id %q", id))
	if err != nil || len(uids) != 1 {
		return fmt.Errorf("UID SEARCH for %s: %v %v, want 1 UID", id, uids, err)
	}
	lines, err := c.cmd("UID FETCH " + uids[0] + " (FLAGS)")
	if err != nil {
		return fmt.Errorf("UID FETCH %s (FLAGS): %w", uids[0], err)
	}
	for _, l := range lines {
		if strings.Contains(l, "FLAGS (") && strings.Contains(l, flagsKeyword) {
			return nil
		}
	}
	return fmt.Errorf("UID FETCH %s (FLAGS) answers %q, without %s", uids[0], lines, flagsKeyword)
}

// flagsAnswered judges the answer: one line, for the row's folder, one
// message changed, no error.
func flagsAnswered(body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	var lines []map[string]any
	for {
		var l map[string]any
		if err := dec.Decode(&l); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("the answer %q: %w", body, err)
		}
		lines = append(lines, l)
	}
	if len(lines) != 1 {
		return fmt.Errorf("the answer holds %d lines, want 1: %s", len(lines), body)
	}
	l := lines[0]
	if e, ok := l["error"]; ok {
		return fmt.Errorf("the answer is an error: %v", e)
	}
	if l["mailbox"] != flagsFolder || fmt.Sprint(l["changed"]) != "1" {
		return fmt.Errorf("the answer is %s; want one message changed in %s", body, flagsFolder)
	}
	return nil
}
