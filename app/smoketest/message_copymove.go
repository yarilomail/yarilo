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

const messageCopyMoveCheck = "imap message/copy and message/move through the backend API land the matched messages and move only the moved one"

// The row's own folders, deleted whole after it: the source and the
// destination.
const (
	copySource = "YariloSmokeCopy"
	copyDest   = "YariloSmokeCopied"
)

// checkMessageCopyMove appends two messages by IMAP, copies one and moves the
// other into a second folder through the backend API by Message-ID, and asks
// IMAP where each is: the copied one in both folders, the moved one only in
// the destination.
func checkMessageCopyMove(user, pass string) error {
	stamp := time.Now().UnixNano()
	copied, moved := fmt.Sprintf("<copied.%d@smoke.test>", stamp), fmt.Sprintf("<moved.%d@smoke.test>", stamp)
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	for _, folder := range []string{copySource, copyDest} {
		if _, err := c.cmd(fmt.Sprintf("CREATE %q", folder)); err != nil &&
			!strings.Contains(strings.ToUpper(err.Error()), "ALREADYEXISTS") {
			return fmt.Errorf("CREATE %q: %w", folder, err)
		}
	}
	err = copyMoveRow(c, user, copied, moved)
	if _, cerr := c.cmd("CLOSE"); cerr != nil && err == nil {
		err = fmt.Errorf("CLOSE: %w", cerr)
	}
	for _, folder := range []string{copySource, copyDest} {
		if derr := c.cleanupAfterCheck(folder, nil); derr != nil && err == nil {
			err = fmt.Errorf("cleanup: %w", derr)
		}
	}
	return err
}

func copyMoveRow(c *imapClient, user, copied, moved string) error {
	for _, id := range []string{copied, moved} {
		if err := c.append(copySource, "From: smoke@smoke.test\r\nSubject: smoke copy\r\nMessage-ID: "+id+"\r\n\r\ncopy row\r\n"); err != nil {
			return fmt.Errorf("APPEND to %s: %w", copySource, err)
		}
	}
	base, err := welcomeBackend(user)
	if err != nil {
		return err
	}
	for verb, id := range map[string]string{"copy": copied, "move": moved} {
		code, body, err := adminPostJSON(base, "/api/backend/message/"+verb, map[string]any{
			"user": user, "destination": copyDest,
			"query": fmt.Sprintf("MAILBOX %s HEADER Message-ID %q", copySource, id),
		})
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("message/%s %s: HTTP %d %s %v", verb, user, code, body, err)
		}
		if err := copyMoveAnswered(verb, body); err != nil {
			return err
		}
	}
	for _, w := range []struct {
		folder string
		want   map[string]int
	}{
		{copySource, map[string]int{copied: 1, moved: 0}},
		{copyDest, map[string]int{copied: 1, moved: 1}},
	} {
		if _, err := c.selectFolder(w.folder); err != nil {
			return fmt.Errorf("SELECT %s: %w", w.folder, err)
		}
		for id, want := range w.want {
			uids, err := c.uidSearch(fmt.Sprintf("HEADER Message-Id %q", id))
			if err != nil || len(uids) != want {
				return fmt.Errorf("UID SEARCH in %s for %s: %v %v, want %d UID(s)", w.folder, id, uids, err, want)
			}
		}
	}
	return nil
}

// copyMoveAnswered judges an answer: one line, for the row's source folder,
// one message copied or moved, nothing failed.
func copyMoveAnswered(verb string, body []byte) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	var lines []map[string]any
	for {
		var l map[string]any
		if err := dec.Decode(&l); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("the %s answer %q: %w", verb, body, err)
		}
		lines = append(lines, l)
	}
	if len(lines) != 1 {
		return fmt.Errorf("the %s answer holds %d lines, want 1: %s", verb, len(lines), body)
	}
	l, done := lines[0], map[string]string{"copy": "copied", "move": "moved"}[verb]
	if e, ok := l["error"]; ok {
		return fmt.Errorf("the %s answer is an error: %v", verb, e)
	}
	if l["mailbox"] != copySource || fmt.Sprint(l[done]) != "1" || fmt.Sprint(l["failed"]) != "0" {
		return fmt.Errorf("the %s answer is %s; want one message %s from %s", verb, body, done, copySource)
	}
	return nil
}
