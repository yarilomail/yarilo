package main

import (
	"fmt"
	"time"
)

// checkSMTPMXAlias sends one message to -alias-rcpt through the MX and finds
// it in the INBOX of -alias-user, the mailbox the alias delivers to.
func checkSMTPMXAlias() error {
	marker := "xalias-" + uniqueID()
	if err := mxAliasSend(marker); err != nil {
		return err
	}
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("alias: %w", err)
	}
	defer c.close()
	if err := c.login(*flagAliasUser, *flagAliasPass); err != nil {
		return fmt.Errorf("alias: login %q: %w", *flagAliasUser, err)
	}
	return aliasProbeInInbox(c, marker)
}

// mxAliasSend goes through the PROXY port as an outside client, so the
// message meets the receive checks of the MX, not its trusted networks.
func mxAliasSend(marker string) error {
	conn, err := proxyConnect("alias")
	if err != nil {
		return err
	}
	defer conn.Close()
	return mxSendProbe(conn, "alias", *flagAliasRcpt, marker)
}

// aliasProbeInInbox waits for the one marked message in INBOX and removes it.
// A probe in Junk is a failure that names Junk: the row is about INBOX.
func aliasProbeInInbox(c *imapClient, marker string) error {
	deadline := time.Now().Add(*flagTimeout * 3)
	for {
		if _, err := c.selectFolder("INBOX"); err != nil {
			return fmt.Errorf("alias: select INBOX: %w", err)
		}
		uids, err := c.uidSearch("HEADER SUBJECT " + marker)
		if err != nil {
			return fmt.Errorf("alias: uid search INBOX: %w", err)
		}
		switch {
		case len(uids) == 1:
			if err := c.deleteUIDs(uids); err != nil {
				return fmt.Errorf("alias: remove the probe: %w", err)
			}
			return nil
		case len(uids) > 1:
			return fmt.Errorf("alias: %d messages in INBOX carry the marker %s", len(uids), marker)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if _, err := c.selectFolder("Junk"); err == nil {
		if uids, err := c.uidSearch("HEADER SUBJECT " + marker); err == nil && len(uids) > 0 {
			return fmt.Errorf("alias: the probe to %s is in Junk of %s, not in INBOX (marker %s)", *flagAliasRcpt, *flagAliasUser, marker)
		}
	}
	return fmt.Errorf("alias: the probe to %s never reached the INBOX of %s (marker %s)", *flagAliasRcpt, *flagAliasUser, marker)
}
