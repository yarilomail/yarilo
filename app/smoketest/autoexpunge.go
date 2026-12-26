package main

import (
	"fmt"
	"strings"
	"time"
)

const autoexpungeCheck = "imap a folder whose rule keeps one message holds one after the session that left two ends"

// autoexpungeFolder is the row's folder: the stand configures it with
// autoexpunge_max_mails 1 and auto no, so the row makes it and deletes it.
const autoexpungeFolder = "YariloSmokeExpiring"

// autoexpungeWait is how long the row waits for the run the logout started.
var autoexpungeWait = 15 * time.Second

// checkAutoexpunge appends two messages to the rule's folder, logs out, and
// waits for a new session to find one: the session's end ran the rule.
func checkAutoexpunge(user, pass string) error {
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	if err := c.login(user, pass); err != nil {
		c.close()
		return fmt.Errorf("imap login: %w", err)
	}
	if _, err := c.cmd(fmt.Sprintf("CREATE %q", autoexpungeFolder)); err != nil &&
		!strings.Contains(strings.ToUpper(err.Error()), "ALREADYEXISTS") {
		c.close()
		return fmt.Errorf("CREATE %q: %w", autoexpungeFolder, err)
	}
	for i := range 2 {
		body := fmt.Sprintf("From: smoke@smoke.test\r\nSubject: smoke autoexpunge %d\r\n\r\nautoexpunge row\r\n", i)
		if err := c.append(autoexpungeFolder, body); err != nil {
			c.close()
			return fmt.Errorf("APPEND to %s: %w", autoexpungeFolder, err)
		}
	}
	_, err = c.cmd("LOGOUT")
	c.close()
	if err != nil && !strings.Contains(err.Error(), "EOF") {
		return fmt.Errorf("LOGOUT: %w", err)
	}
	err = autoexpungeLeft(user, pass)
	if derr := autoexpungeCleanup(user, pass); derr != nil && err == nil {
		err = fmt.Errorf("cleanup: %w", derr)
	}
	return err
}

// autoexpungeLeft opens new sessions until the folder holds one message or
// the wait is over.
func autoexpungeLeft(user, pass string) error {
	deadline := time.Now().Add(autoexpungeWait)
	for {
		n, err := autoexpungeCount(user, pass)
		if err == nil && n == 1 {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%s holds %d messages %s after the logout, want 1", autoexpungeFolder, n, autoexpungeWait)
		}
		time.Sleep(time.Second)
	}
}

func autoexpungeCount(user, pass string) (int, error) {
	c, err := imapDial()
	if err != nil {
		return 0, fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return 0, fmt.Errorf("imap login: %w", err)
	}
	n, err := c.selectFolder(autoexpungeFolder)
	if err != nil {
		return 0, fmt.Errorf("SELECT %s: %w", autoexpungeFolder, err)
	}
	if _, err := c.cmd("CLOSE"); err != nil {
		return 0, fmt.Errorf("CLOSE: %w", err)
	}
	return n, nil
}

func autoexpungeCleanup(user, pass string) error {
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	return c.cleanupAfterCheck(autoexpungeFolder, nil)
}
