package main

import (
	"errors"
	"flag"
	"fmt"
	"sort"
	"strings"
)

// A job gives the test passwords through env, so they are not in the argv of
// the process in its pod (#3063); a -*-pass flag stays for a run by hand.
// applyPasswordEnv reads both by name, so a test can pass its own flag set.
var (
	_ = flag.String("password-env", "", "name of the environment variable that holds the password of every -*-pass flag not given and of every -fts-copy-users entry without one")
	_ = flag.String("static-pass-env", "", "name of the environment variable that holds -static-pass")
)

// sharedPassword is the one -password-env named, for -fts-copy-users entries
// that carry no password.
var sharedPassword string

// applyPasswordEnv fills the password flags from the variables the two -*-env
// flags name. A password given both ways, or a variable not set or empty,
// is an error, so every password has one source.
func applyPasswordEnv(fs *flag.FlagSet, lookup func(string) (string, bool)) error {
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	read := func(flagName, envName string) (string, error) {
		v, ok := lookup(envName)
		if !ok {
			return "", fmt.Errorf("-%s: %s is not set", flagName, envName)
		}
		if v == "" {
			return "", fmt.Errorf("-%s: %s is empty", flagName, envName)
		}
		return v, nil
	}
	if env := fs.Lookup("static-pass-env").Value.String(); env != "" {
		if given["static-pass"] {
			return errors.New("-static-pass and -static-pass-env are both set; give one")
		}
		v, err := read("static-pass-env", env)
		if err != nil {
			return err
		}
		if err := fs.Set("static-pass", v); err != nil {
			return err
		}
	}
	env := fs.Lookup("password-env").Value.String()
	if env == "" {
		return nil
	}
	var both []string
	fs.VisitAll(func(f *flag.Flag) {
		if strings.HasSuffix(f.Name, "-pass") && f.Name != "static-pass" && given[f.Name] {
			both = append(both, "-"+f.Name)
		}
	})
	if len(both) > 0 {
		sort.Strings(both)
		return fmt.Errorf("-password-env and %s are both set; give one", strings.Join(both, ", "))
	}
	v, err := read("password-env", env)
	if err != nil {
		return err
	}
	sharedPassword = v
	var serr error
	fs.VisitAll(func(f *flag.Flag) {
		if serr == nil && strings.HasSuffix(f.Name, "-pass") && f.Name != "static-pass" {
			serr = fs.Set(f.Name, v)
		}
	})
	return serr
}
