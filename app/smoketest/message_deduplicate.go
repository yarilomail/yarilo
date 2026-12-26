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

const messageDeduplicateCheck = "imap message/deduplicate through the backend API leaves one of two copies IMAP then reads"

// dedupFolder is the row's own folder, deleted whole after it.
const dedupFolder = "YariloSmokeDedup"

// checkMessageDeduplicate appends one message twice by IMAP, deduplicates the
// folder by Message-ID through the backend API, and counts what IMAP finds.
func checkMessageDeduplicate(user, pass string) error {
	id := fmt.Sprintf("<dedup.%d@smoke.test>", time.Now().UnixNano())
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	if _, err := c.cmd(fmt.Sprintf("CREATE %q", dedupFolder)); err != nil &&
		!strings.Contains(strings.ToUpper(err.Error()), "ALREADYEXISTS") {
		return fmt.Errorf("CREATE %q: %w", dedupFolder, err)
	}
	err = dedupRow(c, user, id)
	if _, cerr := c.cmd("CLOSE"); cerr != nil && err == nil {
		err = fmt.Errorf("CLOSE: %w", cerr)
	}
	if derr := c.cleanupAfterCheck(dedupFolder, nil); derr != nil && err == nil {
		err = fmt.Errorf("cleanup: %w", derr)
	}
	return err
}

func dedupRow(c *imapClient, user, id string) error {
	for i := 0; i < 2; i++ {
		if err := c.append(dedupFolder, "From: smoke@smoke.test\r\nSubject: smoke dedup\r\nMessage-ID: "+id+"\r\n\r\ndedup row\r\n"); err != nil {
			return fmt.Errorf("APPEND to %s: %w", dedupFolder, err)
		}
	}
	base, err := welcomeBackend(user)
	if err != nil {
		return err
	}
	code, body, err := adminPostJSON(base, "/api/backend/message/deduplicate", map[string]any{
		"user": user, "by_message_id": true, "query": "MAILBOX " + dedupFolder + " ALL",
	})
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("message/deduplicate %s: HTTP %d %s %v", user, code, body, err)
	}
	if err := dedupAnswered(body); err != nil {
		return err
	}
	if _, err := c.selectFolder(dedupFolder); err != nil {
		return fmt.Errorf("SELECT %s: %w", dedupFolder, err)
	}
	uids, err := c.uidSearch(fmt.Sprintf("HEADER Message-Id %q", id))
	if err != nil || len(uids) != 1 {
		return fmt.Errorf("UID SEARCH for %s: %v %v, want 1 UID", id, uids, err)
	}
	return nil
}

// dedupAnswered judges the answer: one line, for the row's folder, one
// message expunged, none failed, no error.
func dedupAnswered(body []byte) error {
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
	if l["mailbox"] != dedupFolder || fmt.Sprint(l["expunged"]) != "1" || fmt.Sprint(l["failed"]) != "0" {
		return fmt.Errorf("the answer is %s; want one message expunged in %s", body, dedupFolder)
	}
	return nil
}
