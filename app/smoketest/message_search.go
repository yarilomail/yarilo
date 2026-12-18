package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const messageSearchCheck = "imap message/search through the backend API finds an appended message, with its fields"

// searchFolder is the row's own folder, deleted whole after it.
const searchFolder = "YariloSmokeSearch"

// checkMessageSearch appends a message by IMAP and asks the backend API's
// message/search for it by folder and Message-ID: one line, the UID IMAP
// sees, and the header the message was appended with.
func checkMessageSearch(user, pass string) error {
	id := fmt.Sprintf("<search.%d@smoke.test>", time.Now().UnixNano())
	msg := "From: smoke@smoke.test\r\nSubject: smoke search\r\nMessage-ID: " + id + "\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b1\r\n\r\n" +
		"--b1\r\nContent-Type: text/plain\r\n\r\nsearch row\r\n" +
		"--b1\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\n\r\nAAECAw==\r\n--b1--\r\n"
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	if _, err := c.cmd(fmt.Sprintf("CREATE %q", searchFolder)); err != nil &&
		!strings.Contains(strings.ToUpper(err.Error()), "ALREADYEXISTS") {
		return fmt.Errorf("CREATE %q: %w", searchFolder, err)
	}
	err = searchRow(c, user, id, msg)
	if _, cerr := c.cmd("CLOSE"); cerr != nil && err == nil {
		err = fmt.Errorf("CLOSE: %w", cerr)
	}
	if derr := c.cleanupAfterCheck(searchFolder, nil); derr != nil && err == nil {
		err = fmt.Errorf("cleanup: %w", derr)
	}
	return err
}

func searchRow(c *imapClient, user, id, msg string) error {
	if err := c.append(searchFolder, msg); err != nil {
		return fmt.Errorf("APPEND to %s: %w", searchFolder, err)
	}
	if _, err := c.selectFolder(searchFolder); err != nil {
		return fmt.Errorf("SELECT %s: %w", searchFolder, err)
	}
	uids, err := c.uidSearch(fmt.Sprintf("HEADER Message-Id %q", id))
	if err != nil || len(uids) != 1 {
		return fmt.Errorf("UID SEARCH for %s: %v %v, want one UID", id, uids, err)
	}
	fetch, err := c.cmd("UID FETCH " + uids[0] + " (BODY.PEEK[1] BINARY.PEEK[2])")
	if err != nil {
		return fmt.Errorf("UID FETCH %s: %w", uids[0], err)
	}
	base, err := welcomeBackend(user)
	if err != nil {
		return err
	}
	code, body, err := adminPostJSON(base, "/api/backend/message/search", map[string]any{
		"user":   user,
		"query":  fmt.Sprintf("MAILBOX %s HEADER Message-ID %q", searchFolder, id),
		"fields": []string{"mailbox", "uid", "hdr", "body.1", "binary.2"},
	})
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("message/search %s: HTTP %d %s %v", user, code, body, err)
	}
	return searchSeen(body, uids[0], id, fetch)
}

// fetchSection is the literal a FETCH line carries after item ("BODY[1]"):
// cmd joins the literal into the line it came in. BINARY's is a literal8,
// "~{n}" (RFC 3516 4.3); BODY's a plain "{n}".
func fetchSection(fetch []string, item string) (string, bool) {
	for _, l := range fetch {
		open := " {"
		i := strings.Index(l, item+open)
		if i < 0 {
			open = " ~{"
			i = strings.Index(l, item+open)
		}
		if i < 0 {
			continue
		}
		rest := l[i+len(item)+len(open):]
		j := strings.IndexByte(rest, '}')
		if j < 0 {
			return "", false
		}
		n, err := strconv.Atoi(rest[:j])
		if err != nil || len(rest) < j+1+n {
			return "", false
		}
		return rest[j+1 : j+1+n], true
	}
	return "", false
}

// searchSeen judges the answer: one line, no error, in the row's folder, at
// the UID IMAP found, with the Message-ID in its header, and the part and the
// decoded part IMAP FETCH gave for the same message.
func searchSeen(body []byte, uid, id string, fetch []string) error {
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
	hdr, _ := base64.StdEncoding.DecodeString(fmt.Sprint(l["hdr"]))
	if l["mailbox"] != searchFolder || fmt.Sprint(l["uid"]) != uid || !strings.Contains(string(hdr), "Message-ID: "+id) {
		return fmt.Errorf("the match is %v in %v, header %q; want UID %s in %s with %s", l["uid"], l["mailbox"], hdr, uid, searchFolder, id)
	}
	for field, item := range map[string]string{"body.1": "BODY[1]", "binary.2": "BINARY[2]"} {
		want, ok := fetchSection(fetch, item)
		got, _ := base64.StdEncoding.DecodeString(fmt.Sprint(l[field]))
		if !ok || string(got) != want {
			return fmt.Errorf("%s is %q, IMAP FETCH %s gave %q (found %v)", field, got, item, want, ok)
		}
	}
	return nil
}
