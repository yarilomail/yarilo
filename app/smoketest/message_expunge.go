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

const messageExpungeCheck = "imap message/expunge through the backend API removes the matched message and keeps the other"

// expungeFolder is the row's own folder, deleted whole after it.
const expungeFolder = "YariloSmokeExpunge"

// checkMessageExpunge appends two messages by IMAP, expunges one through the
// backend API's message/expunge by folder and Message-ID, and asks IMAP what
// is left: the other one only.
func checkMessageExpunge(user, pass string) error {
	stamp := time.Now().UnixNano()
	gone, kept := fmt.Sprintf("<expunge.%d@smoke.test>", stamp), fmt.Sprintf("<kept.%d@smoke.test>", stamp)
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	if _, err := c.cmd(fmt.Sprintf("CREATE %q", expungeFolder)); err != nil &&
		!strings.Contains(strings.ToUpper(err.Error()), "ALREADYEXISTS") {
		return fmt.Errorf("CREATE %q: %w", expungeFolder, err)
	}
	err = expungeRow(c, user, gone, kept)
	if _, cerr := c.cmd("CLOSE"); cerr != nil && err == nil {
		err = fmt.Errorf("CLOSE: %w", cerr)
	}
	if derr := c.cleanupAfterCheck(expungeFolder, nil); derr != nil && err == nil {
		err = fmt.Errorf("cleanup: %w", derr)
	}
	return err
}

func expungeRow(c *imapClient, user, gone, kept string) error {
	for _, id := range []string{gone, kept} {
		if err := c.append(expungeFolder, "From: smoke@smoke.test\r\nSubject: smoke expunge\r\nMessage-ID: "+id+"\r\n\r\nexpunge row\r\n"); err != nil {
			return fmt.Errorf("APPEND to %s: %w", expungeFolder, err)
		}
	}
	base, err := welcomeBackend(user)
	if err != nil {
		return err
	}
	code, body, err := adminPostJSON(base, "/api/backend/message/expunge", map[string]any{
		"user":  user,
		"query": fmt.Sprintf("MAILBOX %s HEADER Message-ID %q", expungeFolder, gone),
	})
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("message/expunge %s: HTTP %d %s %v", user, code, body, err)
	}
	if err := expungeAnswered(body); err != nil {
		return err
	}
	if _, err := c.selectFolder(expungeFolder); err != nil {
		return fmt.Errorf("SELECT %s: %w", expungeFolder, err)
	}
	for id, want := range map[string]int{gone: 0, kept: 1} {
		uids, err := c.uidSearch(fmt.Sprintf("HEADER Message-Id %q", id))
		if err != nil || len(uids) != want {
			return fmt.Errorf("UID SEARCH for %s after the expunge: %v %v, want %d UID(s)", id, uids, err, want)
		}
	}
	return nil
}

// expungeAnswered judges the answer: one line, for the row's folder, one
// message expunged, nothing failed.
func expungeAnswered(body []byte) error {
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
	if l["mailbox"] != expungeFolder || fmt.Sprint(l["expunged"]) != "1" || fmt.Sprint(l["failed"]) != "0" {
		return fmt.Errorf("the answer is %s; want one message expunged from %s", body, expungeFolder)
	}
	return nil
}
