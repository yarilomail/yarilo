package main

import (
	"flag"
	"strings"
	"testing"
)

func passwordFlags(t *testing.T, args ...string) *flag.FlagSet {
	t.Helper()
	fs := flag.NewFlagSet("smoketest", flag.ContinueOnError)
	for _, n := range []string{"imap-pass", "pop3-pass", "static-pass", "passwd-file-user", "password-env", "static-pass-env"} {
		fs.String(n, "", "")
	}
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return fs
}

func TestPasswordsComeFromTheEnvironment(t *testing.T) {
	env := map[string]string{"PW": "shared-pw", "STATIC": "static-pw", "EMPTY": ""}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	tests := []struct {
		name    string
		args    []string
		want    map[string]string
		wantErr string
	}{
		{name: "the shared variable fills every -*-pass but -static-pass", args: []string{"-password-env=PW", "-passwd-file-user=u1"},
			want: map[string]string{"imap-pass": "shared-pw", "pop3-pass": "shared-pw", "static-pass": "", "passwd-file-user": "u1"}},
		{name: "the static variable fills -static-pass", args: []string{"-password-env=PW", "-static-pass-env=STATIC"},
			want: map[string]string{"imap-pass": "shared-pw", "static-pass": "static-pw"}},
		{name: "flags alone are kept", args: []string{"-imap-pass=by-hand"},
			want: map[string]string{"imap-pass": "by-hand", "pop3-pass": ""}},
		{name: "a -*-pass with -password-env", args: []string{"-password-env=PW", "-pop3-pass=x", "-imap-pass=y"}, wantErr: "-imap-pass, -pop3-pass are both set"},
		{name: "-static-pass with -static-pass-env", args: []string{"-static-pass-env=STATIC", "-static-pass=x"}, wantErr: "-static-pass and -static-pass-env are both set"},
		{name: "variable not set", args: []string{"-password-env=NONE"}, wantErr: "NONE is not set"},
		{name: "variable empty", args: []string{"-static-pass-env=EMPTY"}, wantErr: "EMPTY is empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sharedPassword = ""
			fs := passwordFlags(t, tt.args...)
			err := applyPasswordEnv(fs, lookup)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one naming %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "-pw") {
					t.Errorf("the error prints a password: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for n, w := range tt.want {
				if got := fs.Lookup(n).Value.String(); got != w {
					t.Errorf("-%s = %q, want %q", n, got, w)
				}
			}
		})
	}
}

// A password flag named otherwise would not be filled by -password-env, and a
// job would have to put that password on its command line again.
func TestEveryPasswordFlagEndsInPass(t *testing.T) {
	// The oauth2 flags name the password grant, not a password.
	other := map[string]bool{"password-env": true, "static-pass-env": true, "fts-copy-users": true,
		"oauth2-token-url": true, "oauth2-client-id": true}
	n := 0
	flag.VisitAll(func(f *flag.Flag) {
		if strings.HasSuffix(f.Name, "-pass") {
			n++
			return
		}
		if strings.Contains(strings.ToLower(f.Usage), "password") && !other[f.Name] {
			t.Errorf("-%s takes a password but does not end in -pass", f.Name)
		}
	})
	if n < 15 {
		t.Errorf("%d -*-pass flags, want the 15 the job gives", n)
	}
}

func TestAnFTSCopyEntryWithoutAPasswordTakesTheSharedOne(t *testing.T) {
	old, oldShared := *flagFTSCopyUsers, sharedPassword
	defer func() { *flagFTSCopyUsers, sharedPassword = old, oldShared }()
	*flagFTSCopyUsers, sharedPassword = "a@d.test,b@d.test:own,c@d.test:", "shared-pw"
	got := ftsCopyAccounts()
	want := []ftsAccount{{"a@d.test", "shared-pw"}, {"b@d.test", "own"}, {"c@d.test", ""}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %v, want %v", i, got[i], want[i])
		}
	}
}
