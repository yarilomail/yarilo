package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
)

func dispatchAutoexpunge(args []string) error {
	if len(args) == 0 {
		printAutoexpungeUsage()
		return nil
	}
	switch args[0] {
	case "run":
		return autoexpungeRun(args[1:])
	default:
		return fmt.Errorf("unknown autoexpunge command %q - available: run", args[0])
	}
}

func printAutoexpungeUsage() {
	fmt.Println(`yarctl backend autoexpunge <command>

Commands:
  run <user|mask>... | --all
      Run the folders' expunge rules (namespaces[].mailboxes.<name>.autoexpunge
      and autoexpunge_max_mails) for the users named, every user a mask
      matches, or every user the userdb lists. A session's end and a delivery
      run them for their user; this is for mailboxes nobody touches, from a
      schedule. A mask and --all need a userdb that lists its users.
      One line per user; exit status 1 when any user failed.`)
}

// autoexpungeAnswer is the route's answer for one user.
type autoexpungeAnswer struct {
	User     string `json:"user"`
	Rules    int    `json:"rules"`
	Expunged int    `json:"expunged"`
	Busy     bool   `json:"busy"`
	NoHome   bool   `json:"no_home"`
	Folders  []struct {
		Namespace string `json:"namespace"`
		Folder    string `json:"folder"`
		Expunged  int    `json:"expunged"`
		ByCount   int    `json:"by_count"`
		ByAge     int    `json:"by_age"`
		Error     string `json:"error"`
	} `json:"folders"`
}

func autoexpungeRun(args []string) error {
	fs := flag.NewFlagSet("autoexpunge run", flag.ContinueOnError)
	all := fs.Bool("all", false, "every user the userdb lists")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *all == (fs.NArg() > 0) {
		return fmt.Errorf("usage: yarctl backend autoexpunge run <user|mask>... | --all")
	}
	var users []string
	var err error
	if *all {
		users, err = iterateUsers()
		if err != nil {
			return fmt.Errorf("--all: the userdb cannot list its users: %w", err)
		}
	} else if users, err = expandUserMasks(fs.Args()); err != nil {
		return err
	}
	failed := 0
	for _, u := range users {
		data, err := backendAPIPost("/api/backend/autoexpunge/run", map[string]any{"user": u})
		if err == nil && outputFormat != "human" {
			err = printJSON(data, nil)
		} else if err == nil {
			err = printAutoexpungeLine(u, data)
		}
		if err != nil {
			fmt.Printf("%s: error: %v\n", u, err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d users failed", failed, len(users))
	}
	return nil
}

// printAutoexpungeLine is one user's line: what went, by folder and rule, or
// why nothing did. A folder that failed fails the user.
func printAutoexpungeLine(user string, data []byte) error {
	var a autoexpungeAnswer
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	var parts, errs []string
	for _, f := range a.Folders {
		name := f.Folder
		if f.Namespace != "" && f.Namespace != "personal" {
			name = f.Namespace + ":" + name
		}
		if f.Error != "" {
			errs = append(errs, name+": "+f.Error)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %d (count %d, age %d)", name, f.Expunged, f.ByCount, f.ByAge))
	}
	switch {
	case a.NoHome:
		fmt.Printf("%s: no mail home yet, nothing to expunge\n", user)
	case a.Rules == 0:
		fmt.Printf("%s: no folder has an expunge rule\n", user)
	case a.Busy:
		fmt.Printf("%s: another process is running the rules for this user\n", user)
	case len(parts) == 0 && len(errs) == 0:
		fmt.Printf("%s: nothing to expunge\n", user)
	case len(parts) > 0:
		fmt.Printf("%s: %d expunged: %s\n", user, a.Expunged, strings.Join(parts, ", "))
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}
