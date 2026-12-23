package main

import (
	"fmt"
	"io"
	"os"
)

func dispatchSieve(args []string) error {
	if len(args) == 0 {
		printSieveUsage()
		return nil
	}
	switch args[0] {
	case "list":
		return sieveList(args[1:])
	case "get":
		return sieveGet(args[1:])
	case "put":
		return sievePut(args[1:])
	case "delete", "del":
		return sieveDelete(args[1:])
	case "activate":
		return sieveActivate(args[1:])
	case "deactivate":
		return sieveDeactivate(args[1:])
	default:
		return fmt.Errorf("unknown sieve command %q - available: list, get, put, delete, activate, deactivate", args[0])
	}
}

func printSieveUsage() {
	fmt.Println(`yarctl backend sieve <command>

Commands:
  list       <user>                          - the user's scripts, the active one marked
  get        <user> <name>                   - one script's text
  put        <user> <name> <file|->          - store a script; checked as ManageSieve PUTSCRIPT checks it
  delete     <user> <name> [--ignore-active] - remove a script (alias: del); the active one only with --ignore-active
  activate   <user> <name>                   - make a script the active one
  deactivate <user>                          - leave the user without an active script

A script replaced while active stays active; a delivery runs the old text or
the new one, never part of one.`)
}

func sieveList(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: yarctl backend sieve list <user>")
	}
	return printJSON(backendAPIPost("/api/backend/sieve/list", map[string]any{"user": args[0]}))
}

func sieveGet(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: yarctl backend sieve get <user> <name>")
	}
	return printJSON(backendAPIPost("/api/backend/sieve/get", map[string]any{"user": args[0], "name": args[1]}))
}

// sievePut reads the script from a file, or from stdin for "-".
func sievePut(args []string) error {
	if len(args) != 3 {
		return fmt.Errorf("usage: yarctl backend sieve put <user> <name> <file|->")
	}
	var src []byte
	var err error
	if args[2] == "-" {
		src, err = io.ReadAll(os.Stdin)
	} else {
		src, err = os.ReadFile(args[2])
	}
	if err != nil {
		return fmt.Errorf("sieve put: read script: %w", err)
	}
	return printJSON(backendAPIPost("/api/backend/sieve/put", map[string]any{
		"user": args[0], "name": args[1], "script": string(src),
	}))
}

func sieveDelete(args []string) error {
	ignoreActive := false
	var pos []string
	for _, a := range args {
		if a == "--ignore-active" {
			ignoreActive = true
			continue
		}
		pos = append(pos, a)
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: yarctl backend sieve delete <user> <name> [--ignore-active]")
	}
	return printJSON(backendAPIPost("/api/backend/sieve/delete", map[string]any{
		"user": pos[0], "name": pos[1], "ignore_active": ignoreActive,
	}))
}

func sieveActivate(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: yarctl backend sieve activate <user> <name>")
	}
	return printJSON(backendAPIPost("/api/backend/sieve/activate", map[string]any{"user": args[0], "name": args[1]}))
}

func sieveDeactivate(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: yarctl backend sieve deactivate <user>")
	}
	return printJSON(backendAPIPost("/api/backend/sieve/activate", map[string]any{"user": args[0], "name": ""}))
}
