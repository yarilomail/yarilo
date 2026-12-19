package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

const authTestCheck = "imap auth/test through the backend API accepts the account password and refuses a wrong one"

// checkAuthTest tries the run's IMAP account through the password test, once
// with its password and once with another, as a login over IMAP would.
func checkAuthTest(user, pass string) error {
	base := strings.TrimRight(*flagBackendAPI, "/")
	for _, tc := range []struct {
		password, want string
	}{{pass, "ok"}, {pass + "-not", "failed"}} {
		code, body, err := adminPostJSON(base, "/api/backend/auth/test", map[string]any{
			"login": user, "password": tc.password, "info": map[string]string{"service": "imap"},
		})
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("auth/test %s: HTTP %d %s %v", user, code, body, err)
		}
		var v struct {
			Result string `json:"result"`
			User   string `json:"user"`
		}
		if err := json.Unmarshal(body, &v); err != nil {
			return fmt.Errorf("auth/test %s: %w", user, err)
		}
		if v.Result != tc.want {
			return fmt.Errorf("auth/test %s: result %q, want %q", user, v.Result, tc.want)
		}
		if tc.want == "ok" && v.User != user {
			return fmt.Errorf("auth/test %s: answered for %q", user, v.User)
		}
	}
	return nil
}
