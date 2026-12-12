package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// cryptCommand is one yarctl crypt command: the backend API route it sends,
// "" for the one that stays local, and what it does in each user_key mode,
// as MAILCRYPT §14.8 tabulates it.
type cryptCommand struct {
	route string
	modes map[string]string
}

var cryptCommands = map[string]cryptCommand{
	"status":                  {"POST /api/backend/crypt/status", allModes("job")},
	"reencrypt":               {"POST /api/backend/crypt/reencrypt", map[string]string{"server": "job", "none": "job", "password": "plain to sealed only, else 409"}},
	"job":                     {"GET /api/backend/crypt/job", allModes("200")},
	"cancel":                  {"DELETE /api/backend/crypt/job", allModes("200")},
	"keys":                    {"GET /api/backend/crypt/keys", allModes("200")},
	"keygen":                  {"", allModes("local: the private key never travels")},
	"user-key password":       {"POST /api/backend/crypt/user-key/password", allModes("by the key's own protection: change and clear a password key, protect a server or none key; 200, 403, 409")},
	"user-key generate":       {"POST /api/backend/crypt/user-key/generate", map[string]string{"server": "200", "none": "200", "password": "password in the body, else 409"}},
	"user-key list":           {"GET /api/backend/crypt/user-key", allModes("200")},
	"user-key export":         {"POST /api/backend/crypt/user-key/export", map[string]string{"server": "200", "none": "200", "password": "password in the body, else 409; wrong 403"}},
	"user-key rewrap":         {"POST /api/backend/crypt/user-key/rewrap", map[string]string{"server": "200", "none": "200, nothing to do", "password": "409"}},
	"user-key rewrap-folders": {"POST /api/backend/crypt/user-key/rewrap-folders", map[string]string{"server": "200", "none": "200", "password": "200; old password keys open with the password in the body, else left and counted"}},
	"folder-key generate":     {"POST /api/backend/crypt/folder-key/generate", allModes("200")},
	"folder-key list":         {"GET /api/backend/crypt/folder-key", allModes("200")},
	"folder-key export":       {"POST /api/backend/crypt/folder-key/export", map[string]string{"server": "200", "none": "200", "password": "personal: password in the body, else 409; public: 200"}},
	"shares sync":             {"POST /api/backend/crypt/shares/sync", map[string]string{"server": "job: copies for named users with a key; prints the folders anyone, groups and keyless users lose", "none": "as server", "password": "409: the server holds no owner's key; sync before the move"}},
	"folder-key drop":         {"POST /api/backend/crypt/folder-key/drop", map[string]string{"server": "200; 409 with the count of messages sealed to it", "none": "200; 409 with the count", "password": "password in the body opens the key for the count, else 409; wrong 403"}},
}

func allModes(v string) map[string]string {
	return map[string]string{"server": v, "none": v, "password": v}
}

// switchCases are the case labels of the first switch in function fn of the
// yarctl sources.
func switchCases(t *testing.T, fn string) []string {
	t.Helper()
	fset := token.NewFileSet()
	files, _ := filepath.Glob("*.go")
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Name.Name != fn {
				continue
			}
			var out []string
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				cc, ok := n.(*ast.CaseClause)
				if !ok {
					return true
				}
				for _, e := range cc.List {
					if bl, ok := e.(*ast.BasicLit); ok {
						s, _ := strconv.Unquote(bl.Value)
						out = append(out, s)
					}
				}
				return true
			})
			return out
		}
	}
	t.Fatalf("no function %s", fn)
	return nil
}

// Every yarctl crypt command has its row: a route the backend API registers
// (keygen alone stays local) and an answer in each user_key mode (MAILCRYPT
// §14.8, reviewer 2026-12-07); no row names a command yarctl lacks.
func TestEveryCryptCommandHasARouteAndAModeRow(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range switchCases(t, "dispatchCrypt") {
		switch c {
		case "user-key", "folder-key", "shares":
			continue
		}
		seen[c] = true
	}
	for _, c := range switchCases(t, "dispatchCryptUserKey") {
		seen["user-key "+c] = true
	}
	for _, c := range switchCases(t, "dispatchCryptFolderKey") {
		seen["folder-key "+c] = true
	}
	for _, c := range switchCases(t, "dispatchCryptShares") {
		seen["shares "+c] = true
	}
	var src strings.Builder
	api, _ := filepath.Glob(filepath.Join("..", "..", "internal", "backendapi", "*.go"))
	for _, p := range api {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
	}
	routes := map[string]bool{}
	for _, m := range regexp.MustCompile(`s\.mux\.Handle\("([A-Z]+ /api/backend/crypt/[^"]*)"`).FindAllStringSubmatch(src.String(), -1) {
		routes[m[1]] = true
	}
	for cmd := range seen {
		row, ok := cryptCommands[cmd]
		if !ok {
			t.Errorf("yarctl crypt %s has no row in the mode table", cmd)
			continue
		}
		if cmd != "keygen" && !routes[row.route] {
			t.Errorf("yarctl crypt %s: the backend API registers no %q", cmd, row.route)
		}
		for _, mode := range []string{"server", "none", "password"} {
			if row.modes[mode] == "" {
				t.Errorf("yarctl crypt %s: no answer under %s", cmd, mode)
			}
		}
	}
	for cmd := range cryptCommands {
		if !seen[cmd] {
			t.Errorf("the mode table names %q, which yarctl crypt does not have", cmd)
		}
	}
}
