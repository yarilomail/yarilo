package managesieve

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/sieve"
)

// PUTSCRIPT and CHECKSCRIPT answer each refusal of the shared write check with
// its RFC 5804 reply, and store nothing.
func TestPutScriptAnswersTheSharedCheck(t *testing.T) {
	for _, tc := range []struct {
		name, src, want string
	}{
		{"compile", "keep", `NO "Script error: `},
		{"forbidden", "require \"vacation\";\nvacation \"x\";\n", `NO (FORBIDDEN) "Extension 'vacation' is not permitted."`},
		{"redirect", "redirect \"a@example.com\";\n", `NO "Script error: local policy prohibits the use of a redirect action."`},
		{"reserved", "", `NO "Script name is reserved."`},
		{"server error", "keep;\n", `NO "Server error checking quota."`},
	} {
		for _, cmd := range []string{"PUTSCRIPT", "CHECKSCRIPT"} {
			if cmd == "CHECKSCRIPT" && (tc.name == "reserved" || tc.name == "server error") {
				continue
			}
			t.Run(tc.name+"/"+cmd, func(t *testing.T) {
				fs, home := newTestStore(), t.TempDir()
				var store sieve.ScriptStore = fs
				maxScripts := 0
				if tc.name == "server error" {
					store, maxScripts = listFails{fs}, 1
				}
				client, server := net.Pipe()
				sess := &session{
					conn: server, r: bufio.NewReader(server), w: bufio.NewWriter(server),
					username: "u1@example.com", homeDir: home, store: store,
					maxSize: 65536, maxLine: 65536, maxScripts: maxScripts,
					allowedExtensions: sieve.ExtensionSet{Deny: []string{"vacation"}},
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				t.Cleanup(cancel)
				go sess.serve(ctx)
				c := &testClient{t: t, conn: client, r: bufio.NewReader(client)}
				t.Cleanup(c.close)
				c.readUntilResult()
				c.conn.SetDeadline(time.Now().Add(2 * time.Second)) //nolint:errcheck
				name, src := "s", tc.src
				if tc.name == "reserved" {
					name, src = sieve.FallbackDefaultName, "keep;\n"
				}
				arg := "\"" + name + "\" "
				if cmd == "CHECKSCRIPT" {
					arg = ""
				}
				c.send(cmd + " " + arg + "{" + itoa(len(src)) + "+}\r\n" + src + "\r\n")
				lines, _ := c.readUntilResult()
				if got := lines[len(lines)-1]; !strings.HasPrefix(got, tc.want) {
					t.Fatalf("reply %q, want %q", got, tc.want)
				}
				if names, _ := fs.ListScripts(ctx, "u1@example.com", home); len(names) != 0 {
					t.Errorf("stored %v after a refusal", names)
				}
			})
		}
	}
}

// listFails is a store whose listing, which the quota check reads, fails.
type listFails struct{ sieve.ScriptStore }

func (listFails) ListScripts(context.Context, string, string) ([]string, error) {
	return nil, errors.New("store down")
}
