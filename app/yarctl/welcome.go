package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func userWelcome(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: yarctl backend user welcome <user>")
	}
	data, err := backendAPIPost("/api/backend/user/welcome", map[string]any{"user": args[0]})
	return printOutput(data, err, func(b []byte) error {
		var r struct {
			UID uint32 `json:"uid"`
		}
		if err := json.Unmarshal(b, &r); err != nil {
			return err
		}
		fmt.Printf("welcomed %s: UID %d in INBOX\n", args[0], r.UID)
		return nil
	})
}

func dispatchWelcome(args []string) error {
	if len(args) < 2 || args[0] != "template" {
		printWelcomeUsage()
		if len(args) == 0 {
			return nil
		}
		return fmt.Errorf("usage: yarctl backend welcome template list | get <domain|default>")
	}
	switch args[1] {
	case "list":
		if len(args) != 2 {
			return fmt.Errorf("usage: yarctl backend welcome template list")
		}
		data, err := backendAPIPost("/api/backend/welcome/template/list", map[string]any{})
		return printOutput(data, err, func(b []byte) error {
			var r struct {
				Templates []string `json:"templates"`
			}
			if err := json.Unmarshal(b, &r); err != nil {
				return err
			}
			if len(r.Templates) > 0 {
				fmt.Println(strings.Join(r.Templates, "\n"))
			}
			return nil
		})
	case "get":
		if len(args) != 3 {
			return fmt.Errorf("usage: yarctl backend welcome template get <domain|default>")
		}
		data, err := backendAPIPost("/api/backend/welcome/template/get", map[string]any{"name": args[2]})
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	default:
		return fmt.Errorf("unknown welcome template command %q - available: list, get", args[1])
	}
}

func printWelcomeUsage() {
	fmt.Println(`yarctl backend welcome template <command>

Commands:
  list                   - the names that have a welcome text: default and
                           each domain with its own.
  get <domain|default>   - the text as stored, placeholders unfilled.

The texts come from welcome.welcome_message_file; the chart fills it from
components.welcome. A user is welcomed with: yarctl backend user welcome <user>`)
}
