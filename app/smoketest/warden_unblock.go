package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

const wardenUnblockCheck = "warden unblock clears the penalty a failed login left on this address"

// checkWardenUnblock fails one JMAP login, finds the penalty it raised in the
// warden dump, clears it through the backend API and reads it gone; on any
// failure a good login clears it. JMAP: a login proxy exempts a peer in
// xclient.trusted_nets, and a cluster's pods are in them.
func checkWardenUnblock(user, pass string) (err error) {
	before, err := wardenPenalties()
	if err != nil {
		return err
	}
	if lerr := jmapBasicLogin(user, pass+"-not"); lerr == nil {
		return fmt.Errorf("JMAP login %q with a wrong password was accepted", user)
	} else if !errors.Is(lerr, errJMAPRefused) {
		return fmt.Errorf("the failed JMAP login: %w", lerr)
	}
	defer func() {
		if err != nil {
			if cerr := jmapBasicLogin(user, pass); cerr != nil {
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

var errJMAPRefused = errors.New("JMAP login refused")

// jmapBasicLogin asks for the JMAP session resource with Basic auth: nil on
// 200, errJMAPRefused on 401.
func jmapBasicLogin(user, pass string) error {
	url := "https://" + net.JoinHostPort(jmapHost(), *flagJMAPPort) + "/.well-known/jmap"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(user, pass)
	resp, err := jmapClient().Do(req)
	if err != nil {
		return fmt.Errorf("get %s: %w", url, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return errJMAPRefused
	default:
		return fmt.Errorf("get %s: HTTP %d", url, resp.StatusCode)
	}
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
