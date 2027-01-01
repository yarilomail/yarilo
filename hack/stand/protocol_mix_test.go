package stand

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const mixPOP3Summary = `{"time":"2027-01-01T10:00:00Z","level":"INFO","msg":"loadtest: done"}
{
  "durationSeconds": 180.0,
  "commands": {
    "PASS": {
      "count": 900,
      "errors": PASSERR,
      "perSecond": 5.0,
      "maxMs": 20.3
    },
    "RETR": {
      "count": 9000,
      "errors": 0,
      "perSecond": 50.0,
      "maxMs": 31.5
    },
    "RETR check": {
      "count": 9000,
      "errors": WRONG,
      "perSecond": 50.0,
      "maxMs": 0
    },
    "STAT": {
      "count": 900,
      "errors": 0,
      "perSecond": 5.0,
      "maxMs": 3.1
    }
  },
  "errors": 0
}
`

const mixSieveSummary = `{
  "durationSeconds": 180.0,
  "commands": {
    "AUTHENTICATE": {
      "count": 8,
      "errors": 0,
      "perSecond": 0.044,
      "maxMs": 73.4
    },
    "CHECKSCRIPT": {
      "count": 1800,
      "errors": 0,
      "perSecond": 10.0,
      "maxMs": 60.8
    },
    "DELETESCRIPT pair": {
      "count": 900,
      "errors": PAIRERR,
      "perSecond": 5.0,
      "maxMs": 0
    },
    "GETSCRIPT": {
      "count": 3600,
      "errors": 0,
      "perSecond": 20.0,
      "maxMs": 102.2
    },
    "GETSCRIPT check": {
      "count": 3600,
      "errors": 0,
      "perSecond": 20.0,
      "maxMs": 0
    },
    "STARTTLS": {
      "count": 8,
      "errors": 0,
      "perSecond": 0.044,
      "maxMs": 11.4
    },
    "connect": {
      "count": 8,
      "errors": 0,
      "perSecond": 0.044,
      "maxMs": 8.4
    }
  },
  "errors": 0
}
`

func mixFuncs(t *testing.T) string {
	t.Helper()
	return scriptFuncs(t, "protocol-mix-lib.sh", "mix_rates", "mix_compare", "mix_verdict", "mix_clients_fit")
}

// The POP3 figures are PASS and RETR per second; the ManageSieve figure sums
// every command but the login and the client's checks. Errors of a check row
// are wrong answers, apart from the command errors.
func TestMixRates(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, proto, body, want string
	}{
		{"pop3", "pop3", strings.NewReplacer("PASSERR", "0", "WRONG", "0").Replace(mixPOP3Summary),
			"logins_per_s 5.000\nretr_per_s 50.000\nerrors 0\nwrong 0\n"},
		{"pop3 errors and wrong answers apart", "pop3", strings.NewReplacer("PASSERR", "2", "WRONG", "3").Replace(mixPOP3Summary),
			"logins_per_s 5.000\nretr_per_s 50.000\nerrors 2\nwrong 3\n"},
		{"managesieve", "managesieve", strings.ReplaceAll(mixSieveSummary, "PAIRERR", "0"),
			"commands_per_s 30.000\nerrors 0\nwrong 0\n"},
		{"managesieve pair errors are wrong answers", "managesieve", strings.ReplaceAll(mixSieveSummary, "PAIRERR", "4"),
			"commands_per_s 30.000\nerrors 0\nwrong 4\n"},
		{"no summary", "pop3", `{"msg":"loadtest: starting"}` + "\n", "no summary\nrc=1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".log")
			if err := os.WriteFile(f, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got := runFuncs(t, mixFuncs(t), `mix_rates "`+f+`" `+tc.proto+` || echo rc=$?`)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// B is compared with the lower of A1 and A2, and fails more than 10 % under
// it (docs-internal#652 §8.3); a rate one arm lacks fails as incomplete.
func TestMixCompare(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, a1, a2, b, want string
	}{
		{"B above both", "10", "11", "12", "pop3 logins_per_s: A1=10 A2=11 B=12 B vs lower A +20.0%\n"},
		{"the lower A is A2", "12", "10", "9.5", "pop3 logins_per_s: A1=12 A2=10 B=9.5 B vs lower A -5.0%\n"},
		{"exactly 10 % under passes", "10", "10", "9", "pop3 logins_per_s: A1=10 A2=10 B=9 B vs lower A -10.0%\n"},
		{"more than 10 % under fails", "10", "12", "8.9", "pop3 logins_per_s: A1=10 A2=12 B=8.9 B vs lower A -11.0% FAIL\n"},
		{"a zero A fails", "0", "10", "9", "pop3 logins_per_s: A1=0 A2=10 B=9 B vs lower A +0.0% FAIL\n"},
		{"an arm without the rate", "10", "", "9", "pop3 logins_per_s: incomplete (A1=10 A2= B=9) FAIL\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			for _, a := range [][2]string{{"A1", tc.a1}, {"B", tc.b}, {"A2", tc.a2}} {
				if a[1] != "" {
					b.WriteString(a[0] + " pop3 logins_per_s " + a[1] + "\n" + a[0] + " pop3 errors 0\n")
				}
			}
			f := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".txt")
			if err := os.WriteFile(f, []byte(b.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := runFuncs(t, mixFuncs(t), `mix_compare "`+f+`"`); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMixVerdict(t *testing.T) {
	for _, tc := range []struct {
		name, rates, want string
	}{
		{"clean", "logins_per_s 5.000\nerrors 0\nwrong 0\n", ""},
		{"command errors", "errors 2\nwrong 0\n", "command errors 2"},
		{"wrong answers", "errors 0\nwrong 3\n", "wrong answers 3"},
		{"both", "errors 1\nwrong 1\n", "command errors 1; wrong answers 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFuncs(t, mixFuncs(t), `mix_verdict <<< "`+tc.rates+`"`); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// Each arm of the window runs the mix right after its store run, and the
// window compares the arms before it goes back to the cut.
func TestTheReleaseWindowRunsTheMixOnEveryArm(t *testing.T) {
	raw, err := os.ReadFile("release-window.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, arm := range []string{"A1", "B", "A2"} {
		if !regexp.MustCompile(`(?m)^run_arm ` + arm + ` .*; store ` + arm + `; mix ` + arm + `$`).MatchString(s) {
			t.Errorf("arm %s does not run the mix after its store run", arm)
		}
	}
	cmp, back := strings.Index(s, `mix_compare "$W/mix.txt"`), strings.Index(s, `p "back to $TAG"`)
	if cmp < 0 || back < 0 || cmp > back {
		t.Errorf("the mix is not compared before the window goes back to the cut (compare at %d, back at %d)", cmp, back)
	}
}

// A run with more clients than accounts has two clients of one user, which
// write under one lock: the mix then measures the lock, not the protocol.
func TestMixClientsFitTheAccounts(t *testing.T) {
	for _, tc := range []struct {
		name, args, want string
	}{
		{"one per account", "5 d.test:136:140", ""},
		{"fewer than the accounts", "4 d.test:136:140", ""},
		{"one over", "6 d.test:136:140", "6 clients for the 5 accounts of d.test:136:140\n"},
		{"over several ranges", "16 a.test:31:35 b.test:81:85 c.test:131:135", "16 clients for the 15 accounts of a.test:31:35 b.test:81:85 c.test:131:135\n"},
		{"several ranges that fit", "15 a.test:31:35 b.test:81:85 c.test:131:135", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFuncs(t, mixFuncs(t), "mix_clients_fit "+tc.args); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The script's own clients fit its own accounts.
func TestTheMixDefaultsHaveOneClientPerAccountAtMost(t *testing.T) {
	raw, err := os.ReadFile("protocol-mix.sh")
	if err != nil {
		t.Fatal(err)
	}
	def := func(name string) string {
		m := regexp.MustCompile(name + `="\$\{YARILO_` + name + `:-([^}]*)\}"`).FindStringSubmatch(string(raw))
		if m == nil {
			t.Fatalf("protocol-mix.sh has no default for %s", name)
		}
		return m[1]
	}
	for _, p := range [][2]string{{"MIX_POP3_CLIENTS", "MIX_POP3_RANGES"}, {"MIX_SIEVE_CLIENTS", "MIX_SIEVE_RANGE"}} {
		if got := runFuncs(t, mixFuncs(t), "mix_clients_fit "+def(p[0])+" "+def(p[1])); got != "" {
			t.Errorf("%s: %s", p[0], got)
		}
	}
	if !strings.Contains(string(raw), `mix_clients_fit "$MIX_SIEVE_CLIENTS" $MIX_SIEVE_RANGE`) || !strings.Contains(string(raw), `mix_clients_fit "$MIX_POP3_CLIENTS" $MIX_POP3_RANGES`) {
		t.Error("protocol-mix.sh does not check its clients against its accounts before the run")
	}
}
