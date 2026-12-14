package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// previewProbeHTML is the probe's only body part. HTML alone is the case that
// tells the two surfaces apart: JMAP once gave such a message an empty preview
// while the generator both now share gives its text.
const previewProbeHTML = "<html><head><style>p { color: red }</style></head>" +
	"<body><p>preview probe</p><p>fish &amp; chips</p></body></html>"

// previewProbeText is what the generator makes of previewProbeHTML: the style
// dropped, a space per tag, whitespace collapsed, the entity decoded.
const previewProbeText = "preview probe fish & chips"

// Row: IMAP PREVIEW <-> JMAP preview of one message, and the cache between them.
//
// Both protocols answer from one generator and one cached record. The row reads
// the record through LAZY before anything made it (NIL), has Email/get make it,
// reads it again through LAZY, which can only answer from the cache, and
// compares a plain FETCH PREVIEW. A unit test proves the generator; only a
// deployment shows the two surfaces and the cache agreeing.
func checkConsistencyPreview(user, pass string) error {
	marker := consistencyMarker("preview")
	raw := "From: consistency@test.invalid\r\n" +
		"To: " + user + "\r\n" +
		"Subject: " + marker + "\r\n" +
		"Message-ID: <" + uniqueID() + ">\r\n" +
		"Date: Mon, 01 Jan 2029 00:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" + previewProbeHTML + "\r\n"
	if err := lmtpSendRaw("consistency@test.invalid", user, raw); err != nil {
		return fmt.Errorf("deliver: %w", err)
	}

	c, err := imapDial()
	if err != nil {
		return err
	}
	defer c.close()
	if err := c.login(user, pass); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	if _, err := c.selectFolder("INBOX"); err != nil {
		return fmt.Errorf("select INBOX: %w", err)
	}
	uid, err := waitForIMAPProbe(c, marker)
	if err != nil {
		return err
	}
	fetch := func(item string) (string, bool, error) {
		lines, err := c.cmd(fmt.Sprintf("UID FETCH %s (%s)", uid, item))
		if err != nil {
			return "", false, fmt.Errorf("uid fetch %s: %w", item, err)
		}
		return fetchPreview(strings.Join(lines, " "))
	}

	if text, isNil, err := fetch("PREVIEW (LAZY)"); err != nil {
		return err
	} else if !isNil {
		return fmt.Errorf("PREVIEW (LAZY) of a message nothing has read answered %q, want NIL: "+
			"the preview was made or cached before anyone asked for it", text)
	}

	// JMAP makes it first, asked for alone: a request naming no header
	// property once opened no cache, so the record was never written.
	id, err := jmapProbeID(marker)
	if err != nil {
		return err
	}
	args, err := jmapCall(`{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],` +
		`"methodCalls":[["Email/get",{"accountId":"` + jmapAccountID() + `","ids":["` + id + `"],` +
		`"properties":["id","preview"]},"c0"]]}`)
	if err != nil {
		return fmt.Errorf("Email/get: %w", err)
	}
	var got struct {
		List []struct {
			Preview string `json:"preview"`
		} `json:"list"`
	}
	if err := json.Unmarshal(args, &got); err != nil {
		return fmt.Errorf("decode Email/get arguments: %w", err)
	}
	if len(got.List) != 1 {
		return fmt.Errorf("Email/get returned %d messages: %s", len(got.List), args)
	}
	made := got.List[0].Preview
	if made != previewProbeText {
		return fmt.Errorf("jmap preview of an HTML-only message is %q, want %q", made, previewProbeText)
	}

	// LAZY can answer only from the record JMAP wrote.
	cached, isNil, err := fetch("PREVIEW (LAZY)")
	if err != nil {
		return err
	}
	if isNil {
		return fmt.Errorf("PREVIEW (LAZY) after jmap made the preview answered NIL: " +
			"Email/get did not write the record IMAP reads")
	}
	left := newReading(surfIMAP).field("preview", cached)
	right := newReading(surfJMAP).field("preview", made)
	if err := judgeRow("imap<->jmap preview of an HTML-only message", left, right, nil); err != nil {
		return err
	}

	// And a plain FETCH PREVIEW gives the same text.
	plain, isNil, err := fetch("PREVIEW")
	if err != nil {
		return err
	}
	if isNil || plain != made {
		return fmt.Errorf("FETCH PREVIEW answered %q (NIL %v), want %q", plain, isNil, made)
	}
	return nil
}

// fetchPreview reads the PREVIEW item of one FETCH response as the client got
// it: NIL, a quoted string, or a literal whose bytes imapClient.cmd has already
// joined onto the line. It reports NIL apart from an empty string, because RFC
// 8970 gives them different meanings.
func fetchPreview(resp string) (text string, isNil bool, err error) {
	i := strings.Index(resp, "PREVIEW ")
	if i < 0 {
		return "", false, fmt.Errorf("no PREVIEW item in %q", resp)
	}
	rest := resp[i+len("PREVIEW "):]
	switch {
	case strings.HasPrefix(rest, "NIL"):
		return "", true, nil
	case strings.HasPrefix(rest, `"`):
		var b strings.Builder
		for j := 1; j < len(rest); j++ {
			switch rest[j] {
			case '\\':
				j++
				if j < len(rest) {
					b.WriteByte(rest[j])
				}
			case '"':
				return b.String(), false, nil
			default:
				b.WriteByte(rest[j])
			}
		}
		return "", false, fmt.Errorf("unterminated quoted PREVIEW in %q", resp)
	case strings.HasPrefix(rest, "{"):
		end := strings.IndexByte(rest, '}')
		if end < 0 {
			return "", false, fmt.Errorf("bad literal in %q", resp)
		}
		n, err := strconv.Atoi(strings.TrimSuffix(rest[1:end], "+"))
		if err != nil || n < 0 || end+1+n > len(rest) {
			return "", false, fmt.Errorf("bad literal length in %q", resp)
		}
		return rest[end+1 : end+1+n], false, nil
	}
	return "", false, fmt.Errorf("PREVIEW is neither NIL, a string nor a literal in %q", resp)
}
