package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
)

// ── ManageSieve connection (STARTTLS-aware) ───────────────────────────────

// msieveEndpoint is where ManageSieve answers and how it is secured. The
// default stays starttls, which is what this port has always served.
func msieveEndpoint() (endpoint, error) {
	mode, err := parseTLSMode("managesieve-tls", *flagManageSieveTLS)
	if err != nil {
		return endpoint{}, err
	}
	return endpoint{name: "managesieve", host: manageSieveHost(), port: *flagManageSievePort, mode: mode}, nil
}

// msieveDial returns the connection with the capability block consumed, upgraded
// when the mode asks for it.
func msieveDial() (net.Conn, error) {
	ep, err := msieveEndpoint()
	if err != nil {
		return nil, err
	}
	if ep.mode == tlsSSL {
		conn, _, derr := ep.dial()
		if derr != nil {
			return nil, derr
		}
		if _, cerr := msieveReadCapabilities(conn); cerr != nil {
			conn.Close() //nolint:errcheck
			return nil, fmt.Errorf("capabilities: %w", cerr)
		}
		return conn, nil
	}
	addr := net.JoinHostPort(manageSieveHost(), *flagManageSievePort)
	conn, err := (&net.Dialer{Timeout: *flagTimeout}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck

	starttls, err := msieveReadCapabilities(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("capabilities: %w", err)
	}
	if ep.mode == tlsNone {
		return conn, nil
	}
	if !starttls {
		// Asked for and not offered is a refusal, not a reason to continue in
		// the clear: the gate would then report a surface nobody serves.
		conn.Close() //nolint:errcheck
		return nil, fmt.Errorf("managesieve: starttls asked for, and the server advertises none")
	}

	fmt.Fprintf(conn, "STARTTLS\r\n") //nolint:errcheck
	line, err := readLine(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("STARTTLS response: %w", err)
	}
	if !strings.HasPrefix(line, "OK") {
		conn.Close()
		return nil, fmt.Errorf("STARTTLS rejected: %q", line)
	}
	tlsConn := tls.Client(conn, publicTLS(manageSieveHost()))
	if err := tlsConn.HandshakeContext(context.Background()); err != nil {
		tlsConn.Close()
		return nil, fmt.Errorf("STARTTLS handshake: %w", err)
	}
	tlsConn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck
	// Re-read post-TLS capabilities.
	if _, err := msieveReadCapabilities(tlsConn); err != nil {
		tlsConn.Close()
		return nil, fmt.Errorf("post-TLS capabilities: %w", err)
	}
	return tlsConn, nil
}

// msieveReadCapabilities reads the ManageSieve capability block until OK.
// Returns whether STARTTLS was advertised in the block.
func msieveReadCapabilities(conn net.Conn) (starttls bool, err error) {
	for {
		line, err := readLine(conn)
		if err != nil {
			return false, err
		}
		if strings.HasPrefix(line, "OK") {
			return starttls, nil
		}
		if strings.HasPrefix(line, "NO") || strings.HasPrefix(line, "BYE") {
			return false, fmt.Errorf("server error: %q", line)
		}
		if strings.Contains(line, "STARTTLS") {
			starttls = true
		}
	}
}

// msieveAuth performs AUTHENTICATE PLAIN on an already-connected (post-greeting) conn.
func msieveAuth(conn net.Conn, user, pass string) error {
	creds := base64.StdEncoding.EncodeToString([]byte("\x00" + user + "\x00" + pass))
	fmt.Fprintf(conn, "AUTHENTICATE \"PLAIN\" \"%s\"\r\n", creds) //nolint:errcheck
	if err := msieveDrainUntilOK(conn); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	return nil
}

// ── ManageSieve script management ─────────────────────────────────────────

func msieveSetActive(script string) error {
	conn, err := msieveDial()
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := msieveAuth(conn, *flagManageSieveUser, *flagManageSievePass); err != nil {
		return err
	}
	fmt.Fprintf(conn, "PUTSCRIPT %q {%d+}\r\n%s\r\n", sieveScriptNameConst, len(script), script) //nolint:errcheck
	line, err := readLine(conn)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "OK") {
		return fmt.Errorf("PUTSCRIPT: %q", line)
	}
	fmt.Fprintf(conn, "SETACTIVE %q\r\n", sieveScriptNameConst) //nolint:errcheck
	line, err = readLine(conn)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "OK") {
		return fmt.Errorf("SETACTIVE: %q", line)
	}
	fmt.Fprintf(conn, "LOGOUT\r\n") //nolint:errcheck
	return nil
}

func msieveDeactivateAndDelete(name string) {
	conn, err := msieveDial()
	if err != nil {
		return
	}
	defer conn.Close()
	if err := msieveAuth(conn, *flagManageSieveUser, *flagManageSievePass); err != nil {
		return
	}
	fmt.Fprintf(conn, "SETACTIVE \"\"\r\n")        //nolint:errcheck
	readLine(conn)                                 //nolint:errcheck
	fmt.Fprintf(conn, "DELETESCRIPT %q\r\n", name) //nolint:errcheck
	readLine(conn)                                 //nolint:errcheck
	fmt.Fprintf(conn, "LOGOUT\r\n")                //nolint:errcheck
}

// ── SMTP injector (via MX) ────────────────────────────────────────────────

// deliveryGreeting is what the listener expects: an LMTP server answers EHLO
// with "use LHLO", which is what an lmtp-only ingress got (#1202).
func deliveryGreeting() string {
	if strings.EqualFold(*flagDeliveryProto, "lmtp") {
		return "LHLO smoketest"
	}
	return "EHLO smoketest"
}

// lmtpSend delivers and requires the reply to the final dot to be 250: a
// refusal read as a send blames the reader that waits for the message (#1870).
func lmtpSend(id, from, to, subject, body string) error {
	resp, err := lmtpDeliver(id, from, to, subject, body)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resp, "250") {
		return fmt.Errorf("end-of-data: %s", resp)
	}
	return nil
}

// lmtpDeliver returns the reply to the final dot, for a caller that expects a
// refusal and must read its code.
func lmtpDeliver(id, from, to, subject, body string) (string, error) {
	addr := net.JoinHostPort(deliveryHost(), *flagDeliveryPort)
	conn, err := (&net.Dialer{Timeout: *flagTimeout}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("connect %s: %w", addr, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck
	r := bufio.NewReader(conn)

	readResp := func() (string, error) {
		var last string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return "", err
			}
			last = strings.TrimRight(line, "\r\n")
			if len(line) < 4 || line[3] != '-' {
				return last, nil
			}
		}
	}
	cmd := func(c string) (string, error) {
		fmt.Fprintf(conn, "%s\r\n", c)
		return readResp()
	}

	if _, err := readResp(); err != nil {
		return "", fmt.Errorf("greeting: %w", err)
	}
	if resp, err := cmd(deliveryGreeting()); err != nil || !strings.HasPrefix(resp, "250") {
		return "", fmt.Errorf("%s: %s %v", deliveryGreeting(), resp, err)
	}
	if resp, err := cmd("MAIL FROM:<" + from + ">"); err != nil || !strings.HasPrefix(resp, "250") {
		return "", fmt.Errorf("MAIL FROM: %s %v", resp, err)
	}
	if resp, err := cmd("RCPT TO:<" + to + ">"); err != nil {
		return "", fmt.Errorf("RCPT TO: %w", err)
	} else if !strings.HasPrefix(resp, "250") {
		return "", fmt.Errorf("RCPT TO: %s", resp)
	}
	if resp, err := cmd("DATA"); err != nil || !strings.HasPrefix(resp, "354") {
		return "", fmt.Errorf("DATA: %s %v", resp, err)
	}
	ts := time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 +0000")
	fmt.Fprintf(conn, "Message-ID: <%s>\r\nDate: %s\r\nFrom: <%s>\r\nTo: <%s>\r\nSubject: %s\r\n\r\n%s\r\n.\r\n",
		id, ts, from, to, subject, body)
	final, err := readResp()
	if err != nil {
		return "", fmt.Errorf("end-of-data: %w", err)
	}
	cmd("QUIT") //nolint:errcheck
	return final, nil
}

// ── minimal IMAP4rev1 client ───────────────────────────────────────────────

type imapClient struct {
	conn net.Conn
	r    *bufio.Reader
	seq  int
	// tag is the last command's tag, for an exchange that spans more than one
	// write and cannot go through cmd().
	tag string
}

// imapEndpoint is where IMAP answers and how it is secured.
func imapEndpoint() (endpoint, error) {
	mode, err := parseTLSMode("imap-tls", *flagIMAPTLS)
	if err != nil {
		return endpoint{}, err
	}
	return endpoint{
		name: "imap", host: imapHost(), port: *flagIMAPSPort, mode: mode,
		upgrade: lineUpgrade("a000 STARTTLS", "a000 OK"),
	}, nil
}

func imapDial() (*imapClient, error) {
	ep, err := imapEndpoint()
	if err != nil {
		return nil, err
	}
	conn, r, err := ep.dial()
	if err != nil {
		return nil, err
	}
	c := &imapClient{conn: conn, r: r}
	// STARTTLS consumed the greeting to send the command into a settled
	// stream; the upgraded connection sends none of its own.
	if ep.mode != tlsSTARTTLS {
		if _, err := c.r.ReadString('\n'); err != nil {
			conn.Close() //nolint:errcheck
			return nil, fmt.Errorf("greeting: %w", err)
		}
	}
	return c, nil
}

func (c *imapClient) close() { c.conn.Close() }

func (c *imapClient) cmd(command string) ([]string, error) {
	c.seq++
	tag := fmt.Sprintf("S%04d", c.seq)
	// Per-command deadline above the server's fts catch-up budget, so an index
	// wait is not misread as an i/o timeout.
	start := time.Now()
	c.conn.SetDeadline(start.Add(*flagIMAPReadTimeout)) //nolint:errcheck
	defer func() {
		// warn but don't fail; slow commands are usually a legitimate index wait
		if d := time.Since(start); d > *flagTimeout {
			slog.Warn("smoke: slow IMAP command", "command", command, "took", d.Round(time.Second).String())
		}
	}()
	fmt.Fprintf(c.conn, "%s %s\r\n", tag, command)
	var untagged []string
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		// A literal belongs to the response it sits in; read line by line it
		// splits one answer in two (#2008).
		for {
			n, ok := literalLength(line)
			if !ok {
				break
			}
			buf := make([]byte, n)
			if _, err := io.ReadFull(c.r, buf); err != nil {
				return nil, err
			}
			rest, err := c.r.ReadString('\n')
			if err != nil {
				return nil, err
			}
			line += string(buf) + strings.TrimRight(rest, "\r\n")
		}
		if strings.HasPrefix(line, tag+" OK") {
			return untagged, nil
		}
		if strings.HasPrefix(line, tag+" ") {
			return untagged, fmt.Errorf("%s", line)
		}
		untagged = append(untagged, line)
	}
}

func (c *imapClient) login(user, pass string) error {
	_, err := c.cmd(fmt.Sprintf("LOGIN %q %q", user, pass))
	return err
}

func (c *imapClient) selectFolder(folder string) (int, error) {
	lines, err := c.cmd(fmt.Sprintf("SELECT %q", folder))
	if err != nil {
		return 0, err
	}
	for _, l := range lines {
		var n int
		if _, err2 := fmt.Sscanf(l, "* %d EXISTS", &n); err2 == nil {
			return n, nil
		}
	}
	return 0, nil
}

func (c *imapClient) uidSearch(criteria string) ([]string, error) {
	lines, err := c.cmd("UID SEARCH " + criteria)
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "* SEARCH") {
			parts := strings.Fields(l)
			if len(parts) <= 2 {
				return nil, nil
			}
			return parts[2:], nil
		}
	}
	return nil, nil
}

func (c *imapClient) deleteUIDs(uids []string) error {
	if len(uids) == 0 {
		return nil
	}
	if _, err := c.cmd(fmt.Sprintf("UID STORE %s +FLAGS.SILENT (\\Deleted)", strings.Join(uids, ","))); err != nil {
		return err
	}
	_, err := c.cmd("EXPUNGE")
	return err
}

// isMailRoot says whether folder is the mailbox itself: on maildir INBOX is
// the mail root, and deleting it takes the account (#1063).
func isMailRoot(folder string) bool {
	return folder == "" || strings.EqualFold(folder, "INBOX")
}

// deleteFolder refuses the mail root here, not only at the server, and returns
// the error: discarding it let a wrong deletion report success (#1063, #1070).
func (c *imapClient) deleteFolder(folder string) error {
	if isMailRoot(folder) {
		return fmt.Errorf("smoketest: refusing to DELETE %q: that is the mailbox itself, not a folder in it", folder)
	}
	if _, err := c.cmd(fmt.Sprintf("DELETE %q", folder)); err != nil {
		return fmt.Errorf("DELETE %q: %w", folder, err)
	}
	return nil
}

// removeSeeded expunges only what this run injected, by Message-ID: the
// alternative against INBOX is emptying a live mailbox.
func (c *imapClient) removeSeeded(ids []string) error {
	var uids []string
	for _, id := range ids {
		found, err := c.uidSearch(fmt.Sprintf("HEADER Message-Id %q", id))
		if err != nil {
			return fmt.Errorf("UID SEARCH for %s: %w", id, err)
		}
		uids = append(uids, found...)
	}
	if len(uids) == 0 {
		return nil
	}
	return c.deleteUIDs(uids)
}

// ── per-test helpers ───────────────────────────────────────────────────────

func sieveInject(script, from, to, id, subject, body string) error {
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	err := lmtpSend(id, from, to, subject, body)
	return err
}

// sieveInjectRefused runs a script that refuses the delivery and returns the
// reply to the dot. LMTP answers 550 5.7.1 there; an MX accepts and bounces.
func sieveInjectRefused(script, from, to, id, subject, body string) error {
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	resp, err := lmtpDeliver(id, from, to, subject, body)
	if err != nil {
		return err
	}
	if *flagDeliveryProto != "lmtp" {
		if !strings.HasPrefix(resp, "250") {
			return fmt.Errorf("end-of-data: %s, want 250 from an MX", resp)
		}
		return nil
	}
	if !strings.HasPrefix(resp, "550 5.7.1") {
		return fmt.Errorf("end-of-data: %s, want 550 5.7.1", resp)
	}
	return nil
}

func createFolder(user, pass, folder string) error {
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("imap dial: %w", err)
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("imap login: %w", err)
	}
	if _, err := c.cmd(fmt.Sprintf("CREATE %q", folder)); err != nil {
		return fmt.Errorf("CREATE %q: %w", folder, err)
	}
	return nil
}

// cleanupAfterCheck removes a created folder whole and takes only the seeded
// messages out of the mail root -- one place for the destructive choice.
func (c *imapClient) cleanupAfterCheck(folder string, seeded []string) error {
	if isMailRoot(folder) {
		return c.removeSeeded(seeded)
	}
	return c.deleteFolder(folder)
}

// checkFolder waits for the delivery, then cleans up: seeded names what this
// check injected, required when the folder is the mail root (#1063, #1070).
func checkFolder(user, pass, folder string, seeded ...string) error {
	if isMailRoot(folder) && len(seeded) == 0 {
		return fmt.Errorf("smoketest: checkFolder(%q) has nothing to clean up by: "+
			"a check against the mailbox root must name the messages it injected, "+
			"or its cleanup empties the account", folder)
	}
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for {
		c, err := imapDial()
		if err != nil {
			return fmt.Errorf("imap dial: %w", err)
		}
		loginErr := c.login(user, pass)
		if loginErr != nil {
			c.close()
			return fmt.Errorf("imap login: %w", loginErr)
		}
		exists, selErr := c.selectFolder(folder)
		switch {
		case selErr != nil:
			// delivery is async; a SELECT before fileinto :create runs
			// returns NONEXISTENT - keep polling
			lastErr = selErr
		case exists >= 1:
			err := c.cleanupAfterCheck(folder, seeded)
			c.close()
			if err != nil {
				return fmt.Errorf("cleanup after checking %q: %w", folder, err)
			}
			return nil
		}
		c.close()
		if time.Now().After(deadline) {
			if lastErr != nil {
				return fmt.Errorf("folder %q never became selectable: %w", folder, lastErr)
			}
			return fmt.Errorf("expected 1 message in %q, got 0 (timed out)", folder)
		}
		time.Sleep(1 * time.Second)
	}
}

// checkAbsentInInbox fails if any message matching subjectToken exists.
// Single check, no poll loop: absence is confirmed once.
func checkAbsentInInbox(user, pass, subjectToken string) error {
	c, err := imapDial()
	if err != nil {
		return err
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return err
	}
	if _, err := c.selectFolder("INBOX"); err != nil {
		return err
	}
	uids, err := c.uidSearch(fmt.Sprintf("SUBJECT %q", subjectToken))
	if err != nil {
		return err
	}
	if len(uids) > 0 {
		if err := c.deleteUIDs(uids); err != nil {
			fmt.Printf("  cleanup: expunging %d seeded message(s): %v\n", len(uids), err)
		}
		return fmt.Errorf("found %d unexpected message(s) with subject %q in INBOX", len(uids), subjectToken)
	}
	return nil
}

func cleanInboxBySubject(user, pass, subjectToken string) (int, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := imapDial()
		if err != nil {
			return 0, err
		}
		if err := c.login(user, pass); err != nil {
			c.close()
			return 0, err
		}
		if _, err := c.selectFolder("INBOX"); err != nil {
			c.close()
			return 0, err
		}
		uids, err := c.uidSearch(fmt.Sprintf("SUBJECT %q", subjectToken))
		if err != nil {
			c.close()
			return 0, err
		}
		if len(uids) > 0 {
			if err := c.deleteUIDs(uids); err != nil {
				fmt.Printf("  cleanup: expunging %d seeded message(s): %v\n", len(uids), err)
			}
			c.close()
			return len(uids), nil
		}
		c.close()
		if time.Now().After(deadline) {
			return 0, nil
		}
		time.Sleep(1 * time.Second)
	}
}

func uniqueID() string {
	return fmt.Sprintf("sieve-smoke-%d@test", time.Now().UnixNano())
}

const sieveScriptNameConst = "smoke-sieve-plugins"

// ── plugin tests ───────────────────────────────────────────────────────────

func testSieveFileinto(user, pass, to string) error {
	folder := "sieve-test-fileinto"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	script := fmt.Sprintf("require \"fileinto\";\nfileinto %q;\n", folder)
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "fileinto test", "body"); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

func testSieveMailbox(user, pass, to string) error {
	folder := "sieve-test-mailbox"
	// Delete the folder if it survived a previous run so :create starts fresh.
	func() {
		c, err := imapDial()
		if err != nil {
			return
		}
		defer c.close()
		if err := c.login(user, pass); err != nil {
			return
		}
		// A leftover from an earlier run: absence is the usual answer and only
		// something other than "no such mailbox" is worth a line.
		if err := c.deleteFolder(folder); err != nil && !strings.Contains(err.Error(), "NONEXISTENT") {
			fmt.Printf("  pre-clean %q: %v\n", folder, err)
		}
	}()
	script := fmt.Sprintf("require [\"fileinto\",\"mailbox\"];\nfileinto :create %q;\n", folder)
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "mailbox:create test", "body"); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

func testSieveImap4flags(user, pass, to string) error {
	id := uniqueID()
	script := "require \"imap4flags\";\naddflag \"\\\\Flagged\";\nkeep;\n"
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	if err := lmtpSend(id, "sender@test.invalid", to, "imap4flags test", "body"); err != nil {
		return err
	}
	time.Sleep(2 * time.Second)
	c, err := imapDial()
	if err != nil {
		return err
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return err
	}
	if _, err := c.selectFolder("INBOX"); err != nil {
		return err
	}
	uids, err := c.uidSearch(fmt.Sprintf("HEADER Message-ID \"<%s>\"", id))
	if err != nil {
		return err
	}
	if len(uids) == 0 {
		return fmt.Errorf("message not found in INBOX")
	}
	lines, err := c.cmd(fmt.Sprintf("UID FETCH %s (FLAGS)", uids[0]))
	if err != nil {
		return err
	}
	flagged := false
	for _, l := range lines {
		if strings.Contains(l, "\\Flagged") {
			flagged = true
		}
	}
	if err := c.deleteUIDs(uids); err != nil {
		fmt.Printf("  cleanup: expunging %d seeded message(s): %v\n", len(uids), err)
	}
	if !flagged {
		return fmt.Errorf("message is not \\Flagged")
	}
	return nil
}

func testSieveBody(user, pass, to string) error {
	folder := "sieve-test-body"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	token := fmt.Sprintf("XBODY%d", time.Now().UnixNano())
	script := fmt.Sprintf("require [\"fileinto\",\"body\"];\nif body :contains %q { fileinto %q; }\n", token, folder)
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "body test", token); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

func testSieveEnvelope(user, pass, to string) error {
	folder := "sieve-test-envelope"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	script := fmt.Sprintf("require [\"fileinto\",\"envelope\"];\nif envelope \"to\" %q { fileinto %q; }\n", to, folder)
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "envelope test", "body"); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

func testSieveVariables(user, pass, to string) error {
	folder := "sieve-test-variables"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	script := fmt.Sprintf("require [\"fileinto\",\"variables\"];\nset \"f\" %q;\nfileinto \"${f}\";\n", folder)
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "variables test", "body"); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

func testSieveReject(user, pass, to string) error {
	subject := "reject-" + uniqueID()
	script := "require \"reject\";\nreject \"smoke test reject\";\n"
	if err := sieveInjectRefused(script, "", to, uniqueID(), subject, "body"); err != nil {
		return fmt.Errorf("reject: %w", err)
	}
	// The refusal is asserted above; nothing may land either way.
	time.Sleep(5 * time.Second)
	if err := checkAbsentInInbox(user, pass, subject); err != nil {
		return fmt.Errorf("reject: %w", err)
	}
	return nil
}

func testSieveEreject(user, pass, to string) error {
	subject := "ereject-" + uniqueID()
	script := "require \"ereject\";\nereject \"smoke test ereject\";\n"
	if err := sieveInjectRefused(script, "", to, uniqueID(), subject, "body"); err != nil {
		return fmt.Errorf("ereject: %w", err)
	}
	// same as reject: the code is asserted above, the absence here.
	time.Sleep(5 * time.Second)
	if err := checkAbsentInInbox(user, pass, subject); err != nil {
		return fmt.Errorf("ereject: %w", err)
	}
	return nil
}

func testSieveDuplicate(user, pass, to string) error {
	folder := "sieve-test-duplicate"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	fixedID := fmt.Sprintf("sieve-dedup-fixed-%d@test", time.Now().UnixNano())
	script := fmt.Sprintf("require [\"fileinto\",\"duplicate\"];\nif not duplicate { fileinto %q; }\n", folder)
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	for i := 0; i < 2; i++ {
		if err := lmtpSend(fixedID, "sender@test.invalid", to, "dup test", "body"); err != nil {
			return fmt.Errorf("inject %d: %w", i+1, err)
		}
	}
	// clean up the second copy that landed in INBOX via the duplicate path
	c, err := imapDial()
	if err != nil {
		return err
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return err
	}
	if _, err := c.selectFolder("INBOX"); err == nil {
		uids, _ := c.uidSearch(fmt.Sprintf("HEADER Message-ID \"<%s>\"", fixedID))
		if err := c.deleteUIDs(uids); err != nil {
			fmt.Printf("  cleanup: expunging %d seeded message(s): %v\n", len(uids), err)
		}
	}
	return checkFolder(user, pass, folder)
}

func testSieveRelational(user, pass, to string) error {
	folder := "sieve-test-relational"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	script := fmt.Sprintf(
		"require [\"fileinto\",\"relational\"];\n"+
			"if header :count \"ge\" :comparator \"i;ascii-numeric\" \"Subject\" \"1\" {\n"+
			"  fileinto %q;\n}\n", folder)
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "relational test", "body"); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

func testSieveDate(user, pass, to string) error {
	folder := "sieve-test-date"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	script := fmt.Sprintf(
		"require [\"fileinto\",\"date\"];\n"+
			"if date :zone \"+0000\" \"date\" \"year\" \"2026\" {\n"+
			"  fileinto %q;\n}\n", folder)
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	// A fixed Date, so the year the script asks for does not follow the clock.
	raw := "Message-ID: <" + uniqueID() + ">\r\nDate: Wed, 05 Aug 2026 09:30:00 +0000\r\n" +
		"From: <sender@test.invalid>\r\nTo: <" + to + ">\r\nSubject: date test\r\n\r\nbody\r\n"
	if err := lmtpSendRaw("sender@test.invalid", to, raw); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

func testSieveEnotify(user, pass, to string) error {
	token := fmt.Sprintf("XNOTIFY%d", time.Now().UnixNano())
	script := fmt.Sprintf(
		"require \"enotify\";\n"+
			"notify \"mailto:%s?subject=%s\";\n"+
			"keep;\n", to, token)
	// Keep original in INBOX too; inject with real From so notify fires.
	if err := sieveInject(script, "external@other.test", to, uniqueID(), "enotify trigger", "body"); err != nil {
		return err
	}
	// Clean the original trigger message from INBOX.
	cleanInboxBySubject(user, pass, "enotify trigger") //nolint:errcheck

	time.Sleep(10 * time.Second) // allow MX→lmtp→notify→relay-fwd→lmtp delivery chain
	n, err := cleanInboxBySubject(user, pass, token)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no notification email with subject token %q found in INBOX", token)
	}
	return nil
}

// ── main sieve check ───────────────────────────────────────────────────────

func testSieveDebugLog(user, pass, to string) error {
	uidnext := inboxUIDNext(user, pass)
	script := `require ["variables","envelope","vnd.yarilo.debug"];` + "\n" +
		`if envelope :matches "to" "*" { set "to" "${1}"; }` + "\n" +
		`debug_log "smoke: delivering to ${to}";` + "\n" +
		"keep;\n"
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "debug_log test", "debug_log test body"); err != nil {
		return err
	}
	return inboxWaitByUID(user, pass, uidnext, "debug_log: message was not delivered to INBOX")
}

func testSieveEnvironment(user, pass, to string) error {
	folder := "sieve-test-environment"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	// environment :is on vnd.yarilo.username; on match route to the test
	// folder so the assertion is folder-based
	script := `require ["environment","variables","fileinto","mailbox","vnd.yarilo.environment"];` + "\n" +
		`set "dest" "Junk";` + "\n" +
		`if environment :is "vnd.yarilo.username" "` + to + `" {` + "\n" +
		`  set "dest" "` + folder + `";` + "\n" +
		`}` + "\n" +
		`fileinto :create "${dest}";` + "\n"
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "environment test", "body"); err != nil {
		return err
	}
	return checkFolder(user, pass, folder)
}

// testSievePipe verifies vnd.yarilo.pipe is accepted. :try lets the action
// fail silently when the binary is absent, so implicit keep delivers to INBOX.
func testSievePipe(user, pass, to string) error {
	id := uniqueID()
	script := `require ["vnd.yarilo.pipe"];` + "\n" +
		`pipe :try "smoketest-noop";` + "\n"
	if err := sieveInject(script, "sender@test.invalid", to, id, "pipe-try test", "pipe test body"); err != nil {
		return err
	}
	// match by Message-ID: UID-range search flakes when unrelated deliveries race in
	return inboxWaitByID(user, pass, id, "pipe :try: message was not delivered to INBOX after failed pipe")
}

// testSieveExecute verifies vnd.yarilo.execute is accepted. execute is used as
// a test inside if/else so implicit keep delivers to INBOX either way.
func testSieveExecute(user, pass, to string) error {
	uidnext := inboxUIDNext(user, pass)
	script := `require ["vnd.yarilo.execute", "variables"];` + "\n" +
		`set "result" "";` + "\n" +
		`if execute :input "hello" :output "result" "smoketest-noop" {` + "\n" +
		`  keep;` + "\n" +
		`} else {` + "\n" +
		`  keep;` + "\n" +
		`}` + "\n"
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "execute test", "execute test body"); err != nil {
		return err
	}
	return inboxWaitByUID(user, pass, uidnext, "execute test: message was not delivered to INBOX")
}

// testSieveFilter verifies vnd.yarilo.filter is accepted. filter is used as a
// test inside if/else so implicit keep delivers to INBOX either way.
func testSieveFilter(user, pass, to string) error {
	uidnext := inboxUIDNext(user, pass)
	script := `require ["vnd.yarilo.filter"];` + "\n" +
		`if filter "smoketest-noop" {` + "\n" +
		`  keep;` + "\n" +
		`} else {` + "\n" +
		`  keep;` + "\n" +
		`}` + "\n"
	if err := sieveInject(script, "sender@test.invalid", to, uniqueID(), "filter test", "filter test body"); err != nil {
		return err
	}
	return inboxWaitByUID(user, pass, uidnext, "filter test: message was not delivered to INBOX")
}

// inboxWaitByID polls INBOX (30s) until a message with the given Message-ID
// appears, then deletes it. Immune to unrelated deliveries racing into INBOX.
func inboxWaitByID(user, pass, id, failMsg string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := imapDial()
		if err != nil {
			return err
		}
		if err := c.login(user, pass); err != nil {
			c.close()
			return err
		}
		if _, err := c.selectFolder("INBOX"); err != nil {
			c.close()
			return fmt.Errorf("SELECT INBOX: %w", err)
		}
		uids, err := c.uidSearch(fmt.Sprintf("HEADER Message-ID \"<%s>\"", id))
		if err != nil {
			c.close()
			return fmt.Errorf("UID SEARCH: %w", err)
		}
		if len(uids) > 0 {
			if err := c.deleteUIDs(uids); err != nil {
				fmt.Printf("  cleanup: expunging %d seeded message(s): %v\n", len(uids), err)
			}
			c.close()
			return nil
		}
		c.close()
		if time.Now().After(deadline) {
			return fmt.Errorf("%s", failMsg)
		}
		time.Sleep(1 * time.Second)
	}
}

// inboxWaitByUID polls INBOX (30s) for any message with UID >= uidnext.
// UID range search only touches the in-memory fileindex, no per-message reads.
func inboxWaitByUID(user, pass string, uidnext int, failMsg string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := imapDial()
		if err != nil {
			return err
		}
		if err := c.login(user, pass); err != nil {
			c.close()
			return err
		}
		if _, err := c.selectFolder("INBOX"); err != nil {
			c.close()
			return fmt.Errorf("SELECT INBOX: %w", err)
		}
		uids, err := c.uidSearch(fmt.Sprintf("UID %d:*", uidnext))
		if err != nil {
			c.close()
			return fmt.Errorf("UID SEARCH: %w", err)
		}
		if len(uids) > 0 {
			if err := c.deleteUIDs(uids); err != nil {
				fmt.Printf("  cleanup: expunging %d seeded message(s): %v\n", len(uids), err)
			}
			c.close()
			return nil
		}
		c.close()
		if time.Now().After(deadline) {
			return fmt.Errorf("%s", failMsg)
		}
		time.Sleep(1 * time.Second)
	}
}

// inboxUIDNext returns the UIDNEXT value for INBOX, or 1 on any error.
func inboxUIDNext(user, pass string) int {
	c, err := imapDial()
	if err != nil {
		return 1
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return 1
	}
	lines, err := c.cmd(`SELECT "INBOX"`)
	if err != nil {
		return 1
	}
	for _, l := range lines {
		var n int
		if _, e := fmt.Sscanf(l, "* OK [UIDNEXT %d]", &n); e == nil {
			return n
		}
	}
	return 1
}

func checkSieve() error {
	if *flagManageSieveUser == "" {
		return fmt.Errorf("-managesieve-user is required")
	}
	user := *flagManageSieveUser
	pass := *flagManageSievePass
	to := *flagManageSieveUser

	defer msieveDeactivateAndDelete(sieveScriptNameConst)

	offered, err := msieveExtensions(user, pass)
	if err != nil {
		return err
	}
	return runSieveTests(sieveTests, offered, user, pass, to)
}

// sieveTest is one Sieve sub-check and the extensions its scripts require.
type sieveTest struct {
	name  string
	needs []string
	fn    func(user, pass, to string) error
}

var sieveTests = []sieveTest{
	{"fileinto", []string{"fileinto"}, testSieveFileinto},
	{"fileinto+mailbox:create", []string{"fileinto", "mailbox"}, testSieveMailbox},
	{"imap4flags", []string{"imap4flags"}, testSieveImap4flags},
	{"body", []string{"fileinto", "body"}, testSieveBody},
	{"envelope", []string{"fileinto", "envelope"}, testSieveEnvelope},
	{"variables", []string{"fileinto", "variables"}, testSieveVariables},
	{"reject", []string{"reject"}, testSieveReject},
	{"ereject", []string{"ereject"}, testSieveEreject},
	{"duplicate", []string{"fileinto", "duplicate"}, testSieveDuplicate},
	{"relational", []string{"fileinto", "relational"}, testSieveRelational},
	{"date", []string{"fileinto", "date"}, testSieveDate},
	{"vnd.yarilo.debug", []string{"variables", "envelope", "vnd.yarilo.debug"}, testSieveDebugLog},
	{"vnd.yarilo.environment", []string{"environment", "variables", "fileinto", "mailbox", "vnd.yarilo.environment"}, testSieveEnvironment},
	{"vnd.yarilo.pipe", []string{"vnd.yarilo.pipe"}, testSievePipe},
	{"vnd.yarilo.filter", []string{"vnd.yarilo.filter"}, testSieveFilter},
	{"vnd.yarilo.execute", []string{"vnd.yarilo.execute", "variables"}, testSieveExecute},
	{"enotify", []string{"enotify"}, testSieveEnotify},
	{"foreverypart+mime", []string{"foreverypart", "mime", "fileinto"}, testSieveForeverypart},
	{"max_actions", []string{"fileinto", "mailbox"}, testSieveMaxActions},
	{"spamtest", []string{"spamtest", "relational", "fileinto"}, testSieveSpamtest},
	{"mailboxid", []string{"fileinto", "mailboxid"}, testSieveMailboxID},
	{"metadata", []string{"mboxmetadata", "servermetadata", "fileinto"}, testSieveMetadata},
	{"report", []string{"vnd.yarilo.report"}, testSieveReport},
	{"imap objectid", nil, testIMAPObjectID},
}

// runSieveTests runs the sub-checks whose extensions the server offers; one it
// does not offer is skipped, not failed (#2473). Nothing offered skips the row.
func runSieveTests(tests []sieveTest, offered map[string]bool, user, pass, to string) error {
	slog.Info("sieve: start", "total", len(tests))
	var errs, skipped []string
	for i, t := range tests {
		if missing := missingExtensions(t.needs, offered); len(missing) > 0 {
			slog.Info("sieve: SKIP", "n", i+1, "total", len(tests), "test", t.name, "not_offered", strings.Join(missing, ","))
			skipped = append(skipped, t.name)
			continue
		}
		slog.Info("sieve: run", "n", i+1, "total", len(tests), "test", t.name)
		if err := t.fn(user, pass, to); err != nil {
			slog.Error("sieve: FAIL", "n", i+1, "total", len(tests), "test", t.name, "err", err)
			errs = append(errs, fmt.Sprintf("  %s: %v", t.name, err))
		} else {
			slog.Info("sieve: OK", "n", i+1, "total", len(tests), "test", t.name)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("plugin failures:\n%s", strings.Join(errs, "\n"))
	}
	if len(skipped) == len(tests) {
		return unmeasurable("the server offers none of the Sieve extensions the sub-checks need")
	}
	return nil
}

func missingExtensions(needs []string, offered map[string]bool) []string {
	var missing []string
	for _, e := range needs {
		if !offered[e] {
			missing = append(missing, e)
		}
	}
	return missing
}

// msieveExtensions is the SIEVE capability the server answers the user with
// once authenticated: the extensions a script of theirs may require.
func msieveExtensions(user, pass string) (map[string]bool, error) {
	conn, err := msieveDial()
	if err != nil {
		return nil, fmt.Errorf("managesieve dial: %w", err)
	}
	defer conn.Close() //nolint:errcheck
	if err := msieveAuth(conn, user, pass); err != nil {
		return nil, err
	}
	fmt.Fprintf(conn, "CAPABILITY\r\n") //nolint:errcheck
	offered := map[string]bool{}
	for {
		line, err := readLine(conn)
		if err != nil {
			return nil, fmt.Errorf("CAPABILITY: %w", err)
		}
		switch {
		case strings.HasPrefix(line, "OK"):
			return offered, nil
		case strings.HasPrefix(line, "NO"), strings.HasPrefix(line, "BYE"):
			return nil, fmt.Errorf("CAPABILITY: %q", line)
		case strings.HasPrefix(line, `"SIEVE" `):
			for _, e := range strings.Fields(strings.Trim(strings.TrimPrefix(line, `"SIEVE" `), `"`)) {
				offered[e] = true
			}
		}
	}
}

// lmtpSendRaw injects a complete raw message (headers + body) via LMTP, for
// tests that need custom headers (Content-Type multipart, X-Spam-Score, ...).
func lmtpSendRaw(from, to, raw string) error {
	resp, err := lmtpDeliverRaw(from, to, raw)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(resp, "250") {
		return fmt.Errorf("end-of-data: %s", resp)
	}
	return nil
}

// lmtpDeliverRaw is lmtpSendRaw without the verdict: it returns the reply to
// the final dot.
func lmtpDeliverRaw(from, to, raw string) (string, error) {
	addr := net.JoinHostPort(deliveryHost(), *flagDeliveryPort)
	conn, err := (&net.Dialer{Timeout: *flagTimeout}).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("connect %s: %w", addr, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck
	r := bufio.NewReader(conn)
	readResp := func() (string, error) {
		var last string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return "", err
			}
			last = strings.TrimRight(line, "\r\n")
			if len(line) < 4 || line[3] != '-' {
				return last, nil
			}
		}
	}
	cmd := func(c string) (string, error) { fmt.Fprintf(conn, "%s\r\n", c); return readResp() }
	if _, err := readResp(); err != nil {
		return "", fmt.Errorf("greeting: %w", err)
	}
	if resp, err := cmd(deliveryGreeting()); err != nil || !strings.HasPrefix(resp, "250") {
		return "", fmt.Errorf("%s: %s %v", deliveryGreeting(), resp, err)
	}
	if resp, err := cmd("MAIL FROM:<" + from + ">"); err != nil || !strings.HasPrefix(resp, "250") {
		return "", fmt.Errorf("MAIL FROM: %s %v", resp, err)
	}
	if resp, err := cmd("RCPT TO:<" + to + ">"); err != nil || !strings.HasPrefix(resp, "250") {
		return "", fmt.Errorf("RCPT TO: %s %v", resp, err)
	}
	if resp, err := cmd("DATA"); err != nil || !strings.HasPrefix(resp, "354") {
		return "", fmt.Errorf("DATA: %s %v", resp, err)
	}
	fmt.Fprintf(conn, "%s\r\n.\r\n", raw)
	final, err := readResp()
	if err != nil {
		return "", fmt.Errorf("end-of-data: %w", err)
	}
	cmd("QUIT") //nolint:errcheck
	return final, nil
}

func joined(lines []string) string { return strings.Join(lines, "\n") }

// testIMAPObjectID verifies RFC 8474: OBJECTID capability, MAILBOXID in SELECT,
// and EMAILID in FETCH.
func testIMAPObjectID(user, pass, to string) error {
	// empty INBOX + plain keep script so delivery is deterministic
	if err := msieveSetActive("keep;\n"); err != nil {
		return fmt.Errorf("msieve keep: %w", err)
	}

	c, err := imapDial()
	if err != nil {
		return err
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return err
	}
	caps, err := c.cmd("CAPABILITY")
	if err != nil {
		return err
	}
	if !strings.Contains(joined(caps), "OBJECTID") {
		return fmt.Errorf("CAPABILITY missing OBJECTID: %s", joined(caps))
	}
	sel, err := c.cmd(`SELECT "INBOX"`)
	if err != nil {
		return err
	}
	if !strings.Contains(joined(sel), "MAILBOXID (") {
		return fmt.Errorf("SELECT INBOX missing MAILBOXID: %s", joined(sel))
	}
	id := fmt.Sprintf("objectid-%d@test", time.Now().UnixNano())
	if err := lmtpSend(id, "s@test.invalid", to, "objectid", "body"); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	// delivery + indexing is async; re-SELECT and search a few times
	var uids []string
	for i := 0; i < 10; i++ {
		if _, err := c.cmd(`SELECT "INBOX"`); err != nil {
			return err
		}
		uids, _ = c.uidSearch(fmt.Sprintf("HEADER Message-ID \"<%s>\"", id))
		if len(uids) > 0 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if len(uids) == 0 {
		return fmt.Errorf("delivered message not found")
	}
	f, err := c.cmd(fmt.Sprintf("UID FETCH %s (EMAILID)", uids[0]))
	if err != nil {
		return err
	}
	if !strings.Contains(joined(f), "EMAILID (") {
		return fmt.Errorf("FETCH missing EMAILID: %s", joined(f))
	}
	if err := c.deleteUIDs(uids); err != nil {
		fmt.Printf("  cleanup: expunging %d seeded message(s): %v\n", len(uids), err)
	}
	return nil
}

// testSieveForeverypart verifies RFC 5703 foreverypart + mime: a multipart
// message's HTML part routes to a folder.
func testSieveForeverypart(user, pass, to string) error {
	folder := "sieve-test-mime"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	script := "require [\"foreverypart\",\"mime\",\"fileinto\"];\n" +
		"foreverypart { if header :mime :subtype \"Content-Type\" \"html\" { fileinto \"" + folder + "\"; } }\n"
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	id := fmt.Sprintf("mime-%d@test", time.Now().UnixNano())
	raw := "Message-ID: <" + id + ">\r\nFrom: <s@test.invalid>\r\nTo: <" + to + ">\r\nSubject: mime\r\n" +
		"Content-Type: multipart/alternative; boundary=bb\r\n\r\n" +
		"--bb\r\nContent-Type: text/plain\r\n\r\nplain\r\n" +
		"--bb\r\nContent-Type: text/html\r\n\r\n<p>h</p>\r\n--bb--\r\n"
	if err := lmtpSendRaw("s@test.invalid", to, raw); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	return checkFolder(user, pass, folder)
}

// testSieveMaxActions verifies sieve_max_actions: a script exceeding the cap
// aborts and falls back to implicit keep (INBOX).
func testSieveMaxActions(user, pass, to string) error {
	var b strings.Builder
	b.WriteString("require [\"fileinto\",\"mailbox\"];\n")
	for i := 0; i < 40; i++ { // > default cap 32
		fmt.Fprintf(&b, "fileinto :create \"MA%d\";\n", i)
	}
	if err := msieveSetActive(b.String()); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	id := fmt.Sprintf("maxact-%d@test", time.Now().UnixNano())
	if err := lmtpSend(id, "s@test.invalid", to, "maxactions", "body"); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	// implicit keep lands in INBOX, so the cleanup is scoped to this message:
	// the mailbox belongs to the account, not to the smoke run.
	return checkFolder(user, pass, "INBOX", id)
}

// testSieveMailboxID verifies RFC 9042: fileinto :mailboxid delivers to the
// folder carrying the given MAILBOXID rather than the positional fallback.
func testSieveMailboxID(user, pass, to string) error {
	folder := "sieve-test-mboxid"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}

	// Read the target folder's server-assigned MAILBOXID from SELECT.
	c, err := imapDial()
	if err != nil {
		return err
	}
	if err := c.login(user, pass); err != nil {
		c.close()
		return err
	}
	sel, err := c.cmd(fmt.Sprintf("SELECT %q", folder))
	c.close()
	if err != nil {
		return fmt.Errorf("SELECT %q: %w", folder, err)
	}
	mboxID := extractMailboxID(joined(sel))
	if mboxID == "" {
		return fmt.Errorf("SELECT %q missing MAILBOXID: %s", folder, joined(sel))
	}

	// "Fallback" positional catches failed :mailboxid resolution
	script := "require [\"fileinto\",\"mailboxid\"];\n" +
		"fileinto :mailboxid \"" + mboxID + "\" \"Fallback\";\n"
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	id := fmt.Sprintf("mboxid-%d@test", time.Now().UnixNano())
	if err := lmtpSend(id, "s@test.invalid", to, "mailboxid", "body"); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	return checkFolder(user, pass, folder)
}

// extractMailboxID pulls the objectid out of a `MAILBOXID (<id>)` response code.
func extractMailboxID(s string) string {
	const marker = "MAILBOXID ("
	i := strings.Index(s, marker)
	if i < 0 {
		return ""
	}
	rest := s[i+len(marker):]
	j := strings.IndexByte(rest, ')')
	if j < 0 {
		return ""
	}
	return rest[:j]
}

// testSieveMetadata sets a mailbox- and a server-scoped annotation, then
// requires a script keyed on both to route the mail (RFC 5490 §4).
func testSieveMetadata(user, pass, to string) error {
	folder := "sieve-test-meta"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}

	c, err := imapDial()
	if err != nil {
		return err
	}
	if err := c.login(user, pass); err != nil {
		c.close()
		return err
	}
	if _, err := c.cmd(`SETMETADATA "INBOX" (/private/vnd.yarilo.sievetest "vip")`); err != nil {
		c.close()
		return fmt.Errorf("SETMETADATA mailbox: %w", err)
	}
	if _, err := c.cmd(`SETMETADATA "" (/shared/vnd.yarilo.sievetest "on")`); err != nil {
		c.close()
		return fmt.Errorf("SETMETADATA server: %w", err)
	}
	c.close()

	script := "require [\"mboxmetadata\",\"servermetadata\",\"fileinto\"];\n" +
		"if allof(metadata \"INBOX\" \"/private/vnd.yarilo.sievetest\" \"vip\", " +
		"servermetadata \"/shared/vnd.yarilo.sievetest\" \"on\") { fileinto \"" + folder + "\"; }\n"
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	id := fmt.Sprintf("meta-%d@test", time.Now().UnixNano())
	if err := lmtpSend(id, "s@test.invalid", to, "metadata", "body"); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	return checkFolder(user, pass, folder)
}

// testSieveReport requires the script to report its trigger back through
// submission into INBOX, guarded on the subject so it cannot loop.
func testSieveReport(user, pass, to string) error {
	script := "require [\"vnd.yarilo.report\"];\n" +
		"if header :contains \"subject\" \"report-trigger\" {\n" +
		"  report \"abuse\" \"smoke abuse report\" \"" + to + "\";\n" +
		"}\n"
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	id := fmt.Sprintf("report-%d@test", time.Now().UnixNano())
	// A unique token in the subject lets the cleanup name this run's trigger;
	// the script matches :contains, so it still fires.
	trigger := "report-trigger-" + uniqueID()
	if err := lmtpSend(id, "s@test.invalid", to, trigger, "body"); err != nil {
		return fmt.Errorf("inject: %w", err)
	}

	c, err := imapDial()
	if err != nil {
		return err
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return err
	}
	// report submission is async; poll for a delivered multipart/report
	// with the feedback-report content type (excludes the trigger)
	var found bool
	var reportUIDs []string
	for i := 0; i < 30 && !found; i++ {
		c.conn.SetDeadline(time.Now().Add(*flagTimeout)) //nolint:errcheck
		if _, err := c.cmd(`SELECT "INBOX"`); err != nil {
			return err
		}
		uids, _ := c.uidSearch(`HEADER "Content-Type" "feedback-report"`)
		for _, uid := range uids {
			hdr, err := c.cmd(fmt.Sprintf("UID FETCH %s (BODY.PEEK[HEADER])", uid))
			if err != nil {
				continue
			}
			raw := joined(hdr)
			if strings.Contains(raw, "multipart/report") && strings.Contains(raw, "report-type=feedback-report") {
				found = true
				reportUIDs = append(reportUIDs, uid)
				break
			}
		}
		if !found {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if !found {
		return fmt.Errorf("no valid ARF report delivered back to INBOX within timeout")
	}
	// Only what this check put there: nothing in the flags says the account is
	// disposable, so emptying INBOX is not ours to do (#1056).
	if len(reportUIDs) > 0 {
		if err := c.deleteUIDs(reportUIDs); err != nil {
			fmt.Printf("  cleanup: expunging %d report message(s): %v\n", len(reportUIDs), err)
		}
	}
	if _, err := cleanInboxBySubject(user, pass, trigger); err != nil {
		return fmt.Errorf("cleanup of the trigger message: %w", err)
	}
	return nil
}

// testSieveSpamtest verifies RFC 5235 spamtest against the configured
// status header (requires sieve_spamtest_status_header set).
func testSieveSpamtest(user, pass, to string) error {
	folder := "sieve-test-spam"
	if err := createFolder(user, pass, folder); err != nil {
		return fmt.Errorf("pre-create: %w", err)
	}
	script := "require [\"spamtest\",\"relational\",\"comparator-i;ascii-numeric\",\"fileinto\"];\n" +
		"if spamtest :value \"ge\" :comparator \"i;ascii-numeric\" \"8\" { fileinto \"" + folder + "\"; }\n"
	if err := msieveSetActive(script); err != nil {
		return fmt.Errorf("msieve: %w", err)
	}
	id := fmt.Sprintf("spam-%d@test", time.Now().UnixNano())
	raw := "Message-ID: <" + id + ">\r\nFrom: <s@test.invalid>\r\nTo: <" + to + ">\r\nSubject: spam\r\n" +
		"X-Spam-Score: 9\r\n\r\nbuy now\r\n"
	if err := lmtpSendRaw("s@test.invalid", to, raw); err != nil {
		return fmt.Errorf("inject: %w", err)
	}
	return checkFolder(user, pass, folder)
}

// literalLength reads the {N} a line ends with, which says how many bytes of
// the response follow it.
func literalLength(line string) (int, bool) {
	if !strings.HasSuffix(line, "}") {
		return 0, false
	}
	open := strings.LastIndexByte(line, '{')
	if open < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(line[open+1 : len(line)-1])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}
