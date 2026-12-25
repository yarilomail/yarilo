package main

import (
	"fmt"
)

// checkSMTPMXAlias sends one message to -alias-rcpt through the MX and finds
// it in -alias-user, the mailbox the alias delivers to.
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
	return aliasProbeInMailbox(c, marker)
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

// aliasProbeInMailbox finds the one marked message in INBOX or Junk, as
// findProbe does, and removes it: spam policy files a probe from an address
// without reverse DNS into Junk (docs-internal#559).
func aliasProbeInMailbox(c *imapClient, marker string) error {
	_, folder, err := findProbe(c, marker)
	if err != nil {
		return fmt.Errorf("alias: the probe to %s in %s: %w", *flagAliasRcpt, *flagAliasUser, err)
	}
	uids, err := c.uidSearch("HEADER SUBJECT " + marker)
	if err != nil {
		return fmt.Errorf("alias: uid search %s: %w", folder, err)
	}
	if err := c.deleteUIDs(uids); err != nil {
		return fmt.Errorf("alias: remove the probe from %s: %w", folder, err)
	}
	return nil
}
