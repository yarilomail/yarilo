package imap_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func appendPreviewMsg(t *testing.T, c *rawConn, tag, body string) {
	t.Helper()
	c.conn.Write([]byte(tag + " APPEND INBOX {" + itoa(len(body)) + "}\r\n")) //nolint:errcheck
	c.readLine()
	c.conn.Write([]byte(body + "\r\n")) //nolint:errcheck
	for !strings.HasPrefix(c.readLine(), tag+" ") {
	}
}

func removeMessageFiles(t *testing.T, root string) {
	t.Helper()
	n := 0
	_ = filepath.Walk(root, func(p string, info os.FileInfo, _ error) error {
		if info != nil && !info.IsDir() && (strings.Contains(p, "/cur/") || strings.Contains(p, "/new/")) {
			if os.Remove(p) == nil {
				n++
			}
		}
		return nil
	})
	if n == 0 {
		t.Fatal("no message file to remove")
	}
}

// RFC 8970: PREVIEW (LAZY) answers NIL while nothing is cached, and reads no
// disk; PREVIEW makes the text and caches it; after that both forms answer
// from the cache, and the removed message file proves the plain one does.
func TestFetchPreview_LazyIsNILUntilMadeThenServedFromCache(t *testing.T) {
	root, addr := startEnvelopeCacheServer(t)
	c := dialRaw(t, addr)
	c.login()
	appendPreviewMsg(t, c, "p001", "From: a@example.com\r\nSubject: html\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: text/html; charset=utf-8\r\n\r\n"+
		"<html><head><style>p{}</style></head><body><p>Tom &amp; Jerry</p><p>went home</p></body></html>\r\n")
	c.cmd(`SELECT INBOX`)

	if out := c.cmd(`FETCH 1 (PREVIEW (LAZY))`); !strings.Contains(out, "PREVIEW NIL") {
		t.Fatalf("a lazy fetch on a cold cache:\n%s", out)
	}
	const want = `PREVIEW "Tom & Jerry went home"`
	if out := c.cmd(`FETCH 1 (PREVIEW)`); !strings.Contains(out, want) {
		t.Fatalf("PREVIEW did not make the text:\n%s", out)
	}
	if out := c.cmd(`FETCH 1 (PREVIEW (LAZY))`); !strings.Contains(out, want) {
		t.Errorf("a lazy fetch after the text was made:\n%s", out)
	}
	// Only the first command after the removal sees the message: the next
	// sync takes the missing file for an expunge.
	removeMessageFiles(t, root)
	if out := c.cmd(`UID FETCH 1 (UID PREVIEW)`); !strings.Contains(out, want) || strings.Contains(out, " NO ") {
		t.Errorf("PREVIEW not served from the cache:\n%s", out)
	}
}

// A message with no text has an empty preview, never NIL (RFC 8970 §3.2),
// and the empty text is cached like any other.
func TestFetchPreview_NoTextIsEmptyNotNIL(t *testing.T) {
	root, addr := startEnvelopeCacheServer(t)
	c := dialRaw(t, addr)
	c.login()
	appendPreviewMsg(t, c, "p002", "From: a@example.com\r\nSubject: pdf\r\nMIME-Version: 1.0\r\n"+
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n"+
		"--b\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nQUJD\r\n--b--\r\n")
	c.cmd(`SELECT INBOX`)
	if out := c.cmd(`FETCH 1 (PREVIEW)`); !strings.Contains(out, `PREVIEW ""`) {
		t.Fatalf("no-text message:\n%s", out)
	}
	removeMessageFiles(t, root)
	if out := c.cmd(`FETCH 1 (PREVIEW (LAZY))`); !strings.Contains(out, `PREVIEW ""`) {
		t.Errorf("the empty preview was not cached:\n%s", out)
	}
}

// PREVIEW is offered after login.
func TestPreviewIsOffered(t *testing.T) {
	_, addr := startEnvelopeCacheServer(t)
	c := dialRaw(t, addr)
	c.login()
	if out := c.cmd(`CAPABILITY`); !strings.Contains(out, " PREVIEW") {
		t.Errorf("CAPABILITY does not offer PREVIEW:\n%s", out)
	}
}
