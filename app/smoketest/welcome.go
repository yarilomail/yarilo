package main

import (
	"fmt"
	"strings"
)

const welcomeCheck = "imap welcome message in a new mailbox, once"

// checkWelcome logs in twice as a user the run made new: the first login
// finds one message, the welcome, at UID 1, and the second finds still that
// one. The server marks it with a Message-ID of its own, <welcome.…>.
func checkWelcome(user, pass string) error {
	for i := range 2 {
		c, err := imapDial()
		if err != nil {
			return fmt.Errorf("dial: %w", err)
		}
		if err := c.login(user, pass); err != nil {
			c.close()
			return fmt.Errorf("login %d %q: %w", i+1, user, err)
		}
		sel, err := c.cmd("SELECT INBOX")
		if err != nil {
			c.close()
			return fmt.Errorf("login %d: select INBOX: %w", i+1, err)
		}
		fetch, err := c.cmd("UID FETCH 1:* (UID BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)])")
		c.close()
		if err != nil {
			return fmt.Errorf("login %d: fetch: %w", i+1, err)
		}
		if err := welcomeSeen(sel, fetch); err != nil {
			return fmt.Errorf("login %d of %s: %w", i+1, user, err)
		}
	}
	return nil
}

// welcomeSeen judges a SELECT INBOX and a UID FETCH of the Message-IDs: one
// message, UID 1, the server's welcome.
func welcomeSeen(sel, fetch []string) error {
	exists := ""
	for _, l := range sel {
		if n, ok := strings.CutSuffix(strings.TrimPrefix(l, "* "), " EXISTS"); ok {
			exists = n
		}
	}
	if exists != "1" {
		return fmt.Errorf("INBOX holds %q messages, want 1: the welcome alone", exists)
	}
	uid, id := "", ""
	for _, l := range fetch {
		if _, v, ok := strings.Cut(l, "UID "); ok && strings.HasPrefix(l, "* ") {
			uid, _, _ = strings.Cut(v, " ")
		}
		// The header comes as a literal, which cmd joins into the FETCH line.
		if i := strings.Index(strings.ToLower(l), "message-id:"); i >= 0 {
			v := strings.TrimSpace(l[i+len("message-id:"):])
			if j := strings.IndexByte(v, '>'); j >= 0 {
				v = v[:j+1]
			}
			id = strings.ToLower(v)
		}
	}
	if uid != "1" || !strings.HasPrefix(id, "<welcome.") {
		return fmt.Errorf("message UID %q, Message-ID %q; want UID 1 and the welcome's <welcome.…>", uid, id)
	}
	return nil
}
