package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const wardenUnblockCheck = "warden unblock clears the penalty a failed login left on this address"

// checkWardenUnblock fails one login, finds the penalty it left in the warden
// dump, clears it through the backend API and reads it gone. The address is
// the one the server saw, so it is found as the entry the failed login
// raised. Whatever goes wrong after the failed login, a login with the right
// password clears the penalty the existing way before the row returns, so a
// red row cannot slow the logins that come after it.
func checkWardenUnblock(user, pass string) (err error) {
	before, err := wardenPenalties()
	if err != nil {
		return err
	}
	c, err := imapDial()
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	lerr := c.login(user, pass+"-not")
	c.close()
	if lerr == nil {
		return fmt.Errorf("login %q with a wrong password was accepted", user)
	}
	defer func() {
		if err != nil {
			if cerr := checkIMAPLogin(user, pass); cerr != nil {
				err = fmt.Errorf("%w; the login that clears the penalty failed too: %v", err, cerr)
			} else {
				err = fmt.Errorf("%w; the penalty was cleared by a good login", err)
			}
		}
	}()

	after, err := wardenPenalties()
	if err != nil {
		return err
	}
	ip := ""
	for addr, n := range after {
		if n > before[addr] {
			if ip != "" {
				return fmt.Errorf("more than one penalty rose with one failed login: %v", after)
			}
			ip = addr
		}
	}
	if ip == "" {
		return fmt.Errorf("no penalty rose after a failed login (penalty off?): %v", after)
	}

	base := strings.TrimRight(*flagBackendAPI, "/")
	code, body, err := adminPostJSON(base, "/api/backend/warden/unblock", map[string]string{"ip": ip})
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("warden/unblock %s: HTTP %d %s %v", ip, code, body, err)
	}
	var r struct {
		IP      string `json:"ip"`
		Penalty int    `json:"penalty"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return fmt.Errorf("warden/unblock: %w (%s)", err, body)
	}
	if r.IP != ip || r.Penalty != after[ip] {
		return fmt.Errorf("warden/unblock answered %s, want ip %s and the penalty %d it held", body, ip, after[ip])
	}
	left, err := wardenPenalties()
	if err != nil {
		return err
	}
	if n, ok := left[ip]; ok {
		return fmt.Errorf("penalty of %s still %d after the unblock", ip, n)
	}
	return nil
}

// wardenPenalties reads the penalty entries from the backend API's warden
// dump, by address.
func wardenPenalties() (map[string]int, error) {
	url := strings.TrimRight(*flagBackendAPI, "/") + "/api/backend/warden/dump"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if tok := backendAPIToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client, err := backendAPIClient()
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, explainBackendAPITransport(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("warden/dump: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var d struct {
		Penalties []struct {
			IP    string `json:"ip"`
			Count int    `json:"count"`
		} `json:"penalties"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, errors.Join(fmt.Errorf("decode warden/dump: %w", err), errors.New(strings.TrimSpace(string(body))))
	}
	out := make(map[string]int, len(d.Penalties))
	for _, p := range d.Penalties {
		out[p.IP] = p.Count
	}
	return out, nil
}
