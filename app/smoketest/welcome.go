package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const welcomeCheck = "imap welcome message from admin user/create and user/welcome, once"

// checkWelcome makes the structure of a user the run made new, welcomes it,
// finds the one message at the UID the call answered, and is refused a second
// welcome with 409.
func checkWelcome(user, pass string) error {
	base, err := welcomeBackend(user)
	if err != nil {
		return err
	}
	if code, body, err := adminPost(base, "/api/backend/user/create", user); err != nil || code != http.StatusOK {
		return fmt.Errorf("user/create %s: HTTP %d %s %v", user, code, body, err)
	}
	code, body, err := adminPost(base, "/api/backend/user/welcome", user)
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("user/welcome %s: HTTP %d %s %v", user, code, body, err)
	}
	var r struct {
		UID uint32 `json:"uid"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.UID == 0 {
		return fmt.Errorf("user/welcome %s: no UID in %s", user, body)
	}
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	if err := c.login(user, pass); err != nil {
		c.close()
		return fmt.Errorf("login %q: %w", user, err)
	}
	sel, err := c.cmd("SELECT INBOX")
	if err != nil {
		c.close()
		return fmt.Errorf("select INBOX: %w", err)
	}
	fetch, err := c.cmd("UID FETCH 1:* (UID BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)])")
	c.close()
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	if err := welcomeSeen(sel, fetch, fmt.Sprint(r.UID)); err != nil {
		return fmt.Errorf("%s: %w", user, err)
	}
	if code, body, err := adminPost(base, "/api/backend/user/welcome", user); err != nil || code != http.StatusConflict {
		return fmt.Errorf("second user/welcome %s: HTTP %d %s %v, want 409", user, code, body, err)
	}
	return nil
}

// welcomeBackend is the backend API of user's backend, as the director maps
// it, so the writes land where the user's sessions do; -backend-api without
// a director.
func welcomeBackend(user string) (string, error) {
	if *flagDirectorAPI == "" {
		return strings.TrimRight(*flagBackendAPI, "/"), nil
	}
	u, err := url.Parse(*flagBackendAPI)
	if err != nil {
		return "", fmt.Errorf("-backend-api: %w", err)
	}
	c, err := adminClient(*flagDirectorAPI)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		strings.TrimRight(*flagDirectorAPI, "/")+"/api/director/map?user="+url.QueryEscape(user), nil)
	if err != nil {
		return "", err
	}
	if tok := directorAPIToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("director map %s: %w", user, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var m struct {
		Backend string `json:"backend"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &m) != nil || m.Backend == "" {
		return "", fmt.Errorf("director map %s: HTTP %d %s", user, resp.StatusCode, body)
	}
	return u.Scheme + "://" + m.Backend + ":" + u.Port(), nil
}

// adminPost sends {"user": user} to path on the backend API at base.
func adminPost(base, path, user string) (int, []byte, error) {
	return adminPostJSON(base, path, map[string]string{"user": user})
}

// adminPostJSON sends body as JSON to path on the backend API at base.
func adminPostJSON(base, path string, payload any) (int, []byte, error) {
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+path, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := backendAPIToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client, err := adminClient(base)
	if err != nil {
		return 0, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, explainBackendAPITransport(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, bytes.TrimSpace(body), nil
}

// welcomeSeen judges a SELECT INBOX and a UID FETCH of the Message-IDs: one
// message, at uid, the server's welcome.
func welcomeSeen(sel, fetch []string, uid string) error {
	exists := ""
	for _, l := range sel {
		if n, ok := strings.CutSuffix(strings.TrimPrefix(l, "* "), " EXISTS"); ok {
			exists = n
		}
	}
	if exists != "1" {
		return fmt.Errorf("INBOX holds %q messages, want 1: the welcome alone", exists)
	}
	got, id := "", ""
	for _, l := range fetch {
		if _, v, ok := strings.Cut(l, "UID "); ok && strings.HasPrefix(l, "* ") {
			got, _, _ = strings.Cut(v, " ")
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
	if got != uid || !strings.HasPrefix(id, "<welcome.") {
		return fmt.Errorf("message UID %q, Message-ID %q; want UID %s and the welcome's <welcome.…>", got, id, uid)
	}
	return nil
}
