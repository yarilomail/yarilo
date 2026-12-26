package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const sieveAdminCheck = "managesieve lists the sieve scripts the backend API writes"

const sieveAdminScript = "yarilo-smoke-admin"

// checkSieveAdmin writes, reads, refuses and activates a script through the
// backend API, then finds it active over ManageSieve, so both open one store. The user's active script is put back and the script removed however
// the row ends.
func checkSieveAdmin(user string) (err error) {
	base := strings.TrimRight(*flagBackendAPI, "/")
	call := func(verb string, body map[string]any) (int, map[string]any, error) {
		body["user"] = user
		code, raw, err := adminPostJSON(base, "/api/backend/sieve/"+verb, body)
		if err != nil {
			return 0, nil, fmt.Errorf("sieve/%s: %w", verb, err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			return code, nil, fmt.Errorf("sieve/%s: HTTP %d %s", verb, code, raw)
		}
		return code, out, nil
	}
	code, out, err := call("list", map[string]any{})
	if err != nil || code != http.StatusOK {
		return fmt.Errorf("sieve/list: HTTP %d %v %v", code, out, err)
	}
	before, _ := out["active"].(string)
	defer func() {
		_, _, aerr := call("activate", map[string]any{"name": before})
		_, _, derr := call("delete", map[string]any{"name": sieveAdminScript, "ignore_active": true})
		if cerr := errors.Join(aerr, derr); cerr != nil && err == nil {
			err = fmt.Errorf("putting the user's scripts back: %w", cerr)
		}
	}()

	if code, out, err := call("put", map[string]any{"name": sieveAdminScript, "script": "keep;\n"}); err != nil || code != http.StatusOK {
		return fmt.Errorf("sieve/put: HTTP %d %v %v", code, out, err)
	}
	if code, out, err := call("put", map[string]any{"name": sieveAdminScript, "script": "keep"}); err != nil ||
		code != http.StatusUnprocessableEntity || out["step"] != "compile" {
		return fmt.Errorf("a script that does not compile: HTTP %d %v %v, want 422 at the compile step", code, out, err)
	}
	if code, out, err := call("get", map[string]any{"name": sieveAdminScript}); err != nil || code != http.StatusOK || out["script"] != "keep;\n" {
		return fmt.Errorf("sieve/get after the refused write: HTTP %d %v %v, want the stored text", code, out, err)
	}
	if code, out, err := call("activate", map[string]any{"name": sieveAdminScript}); err != nil || code != http.StatusOK {
		return fmt.Errorf("sieve/activate: HTTP %d %v %v", code, out, err)
	}
	if err := msieveActive(sieveAdminScript); err != nil {
		return err
	}
	if code, out, err := call("delete", map[string]any{"name": sieveAdminScript}); err != nil || code != http.StatusConflict {
		return fmt.Errorf("deleting the active script: HTTP %d %v %v, want 409", code, out, err)
	}
	return nil
}

// msieveActive finds the script in LISTSCRIPTS, marked ACTIVE.
func msieveActive(name string) error {
	list, err := msieveListScripts()
	if err != nil {
		return fmt.Errorf("LISTSCRIPTS: %w", err)
	}
	for _, line := range strings.Split(list, "\n") {
		if strings.HasPrefix(line, `"`+name+`"`) {
			if !strings.HasSuffix(line, " ACTIVE") {
				return fmt.Errorf("ManageSieve lists %q, want it active", line)
			}
			return nil
		}
	}
	return fmt.Errorf("ManageSieve does not list %s: %q", name, list)
}
