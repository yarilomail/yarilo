package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"text/tabwriter"
)

// dispatchWarden is the `warden` subtree - introspection of the shared
// connection-accounting service. Routed via the backend plane (backend-api ->
// warden), like `backend who`.
//
//	yarctl warden dump [--output table|json]
//	yarctl warden unblock [--ip ADDR] [--user USER]
func dispatchWarden(args []string) error {
	if len(args) == 0 {
		printWardenUsage()
		return nil
	}
	switch args[0] {
	case "dump":
		return wardenDump(args[1:])
	case "unblock":
		return wardenUnblock(args[1:])
	default:
		return fmt.Errorf("unknown warden command %q - available: dump, unblock", args[0])
	}
}

func printWardenUsage() {
	fmt.Println(`yarctl warden <command>

  dump [--output table|json]          Connection counters per user@IP with their live
                                      sessions, and the per-IP penalty entries
  unblock [--ip ADDR] [--user USER]   Clear the address's auth penalty, take the user's
                                      connection counters down to the user's live
                                      sessions, or both; live sessions stay open`)
}

// wardenUnblockBody is a typed body, not a map: warden is one shared service,
// so the request is not routed to the user's backend pod (resolveBackendUser),
// and an unblock needs no director.
type wardenUnblockBody struct {
	IP   string `json:"ip"`
	User string `json:"user"`
}

// wardenUnblock clears an address's penalty, a user's counters, or both, and
// says what it cleared; nothing to clear is not an error.
func wardenUnblock(args []string) error {
	fs := flag.NewFlagSet("warden unblock", flag.ContinueOnError)
	ip := fs.String("ip", "", "client address whose auth penalty is cleared")
	user := fs.String("user", "", "user whose connection counters go down to the live sessions")
	output := fs.String("output", "table", "table | json")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 || (*ip == "" && *user == "") {
		return fmt.Errorf("usage: yarctl warden unblock [--ip ADDR] [--user USER] [--output table|json]")
	}
	body, err := backendAPIPost("/api/backend/warden/unblock", wardenUnblockBody{IP: *ip, User: *user})
	if err != nil {
		return err
	}
	if *output == "json" {
		os.Stdout.Write(body)
		if n := len(body); n == 0 || body[n-1] != '\n' {
			fmt.Println()
		}
		return nil
	}
	var r struct {
		IP       string `json:"ip"`
		User     string `json:"user"`
		Penalty  int    `json:"penalty"`
		Counters int    `json:"counters"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return fmt.Errorf("parse unblock: %w", err)
	}
	if r.Penalty == 0 && r.Counters == 0 {
		fmt.Println("nothing to clear")
		return nil
	}
	if r.IP != "" {
		fmt.Printf("%s: penalty %d cleared\n", r.IP, r.Penalty)
	}
	if r.User != "" {
		fmt.Printf("%s: %d connections taken off the counters\n", r.User, r.Counters)
	}
	return nil
}

// wardenDump prints the warden state snapshot: per-user@IP connection counters
// with their live session tally (DRIFT = counter - live; non-zero means a leaked
// counter) and the per-IP penalty entries with remaining TTL.
func wardenDump(args []string) error {
	fs := flag.NewFlagSet("warden dump", flag.ContinueOnError)
	output := fs.String("output", "table", "table | json")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: yarctl warden dump [--output table|json]")
	}
	body, err := backendAPIGet("/api/backend/warden/dump")
	if err != nil {
		return err
	}
	if *output == "json" {
		os.Stdout.Write(body)
		if n := len(body); n == 0 || body[n-1] != '\n' {
			fmt.Println()
		}
		return nil
	}

	var d struct {
		Counters []struct {
			Service string `json:"service"`
			UserIP  string `json:"user_ip"`
			Counter int    `json:"counter"`
			Live    int    `json:"live"`
		} `json:"counters"`
		Penalties []struct {
			IP      string `json:"ip"`
			Count   int    `json:"count"`
			TTLSecs int    `json:"ttl_secs"`
		} `json:"penalties"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		return fmt.Errorf("parse dump: %w", err)
	}

	if len(d.Counters) == 0 && len(d.Penalties) == 0 {
		fmt.Println("(no counters or penalties)")
		return nil
	}

	if len(d.Counters) > 0 {
		sort.Slice(d.Counters, func(i, j int) bool {
			if d.Counters[i].UserIP != d.Counters[j].UserIP {
				return d.Counters[i].UserIP < d.Counters[j].UserIP
			}
			return d.Counters[i].Service < d.Counters[j].Service
		})
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "USER@IP\tPROTOCOL\tCOUNTER\tLIVE\tDRIFT")
		for _, c := range d.Counters {
			drift := c.Counter - c.Live
			mark := ""
			if drift != 0 {
				mark = " *"
			}
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d%s\n", c.UserIP, c.Service, c.Counter, c.Live, drift, mark)
		}
		tw.Flush()
	}

	if len(d.Penalties) > 0 {
		sort.Slice(d.Penalties, func(i, j int) bool { return d.Penalties[i].IP < d.Penalties[j].IP })
		fmt.Println()
		pw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(pw, "IP\tPENALTY\tTTL(s)")
		for _, p := range d.Penalties {
			fmt.Fprintf(pw, "%s\t%d\t%d\n", p.IP, p.Count, p.TTLSecs)
		}
		pw.Flush()
	}
	return nil
}
