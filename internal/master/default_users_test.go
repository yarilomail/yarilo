package master

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// A yarilo.yaml without the master_*_user lines runs every component as yarilo,
// read by the servers' own loader; one with master_login_user runs only the
// login proxies as that user, lmtp-login staying with delivery; the auth
// master's session users follow the delivery user (bug 301181).
func TestTheDefaultUserIsYariloAndALoginUserTakesOnlyTheProxies(t *testing.T) {
	comps := []string{"locks", "auth", "warden", "imap", "lmtp", "imap-login", "pop3-login", "lmtp-login"}
	for _, r := range []struct {
		name, extra string
		login       string // the user the login proxies run as
	}{
		{"no user lines", "", "yarilo"},
		{"master_login_user", "  master_login_user: yarilo-login\n", "yarilo-login"},
	} {
		t.Run(r.name, func(t *testing.T) {
			p := newPlanRig(t, comps...)
			yaml := fmt.Sprintf("master:\n  master_components: [%s]\n  master_libexec_dir: %s\n  master_env_dir: %s\n  master_log_path: %s\n  master_run_dir: %s\n%s",
				strings.Join(comps, ", "), p.libexec, p.envDir, p.logs, filepath.Join(p.dir, "run"), r.extra)
			path := filepath.Join(p.dir, "yarilo.yaml")
			if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			me := uint32(os.Getuid())
			// yarilo owns the log directory the rig made; any other name is a
			// user of its own.
			p.chk.Lookup = func(name string) (Account, error) {
				switch name {
				case "yarilo":
					return Account{Name: name, UID: me, GID: me + 1000}, nil
				case "yarilo-login":
					return Account{Name: name, UID: me + 2000, GID: me + 1000}, nil
				}
				return Account{}, fmt.Errorf("no user %s", name)
			}
			// lmtp runs as the delivery user, so it is who may ask the auth
			// master for a session without a password.
			if got := cfg.AuthService.MasterSessionUsers; len(got) != 1 || got[0] != "yarilo" {
				t.Errorf("master_session_users %v, want [yarilo]", got)
			}
			plan, err := p.chk.Build(cfg, path)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range plan.Components {
				want := "yarilo"
				if c.Name == "imap-login" || c.Name == "pop3-login" {
					want = r.login
				}
				if c.Account.Name != want {
					t.Errorf("%s runs as %q, want %q", c.Name, c.Account.Name, want)
				}
			}
		})
	}
}
