package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// policydNow is the clock the "free again" column counts from.
var policydNow = time.Now

// dispatchPolicyd is the policyd plane: the admin port of yarilo-policyd.
func dispatchPolicyd(args []string) error {
	if len(args) == 0 {
		printPolicydUsage()
		return nil
	}
	switch args[0] {
	case "status":
		return cmdPolicydStatus(os.Stdout, args[1:])
	case "reset":
		return cmdPolicydReset(os.Stdout, args[1:])
	case "stats":
		return cmdPolicydStats(os.Stdout, args[1:])
	default:
		return fmt.Errorf("unknown policyd command %q - available: status, reset, stats", args[0])
	}
}

func printPolicydUsage() {
	fmt.Println(`yarctl policyd <command>

Commands:
  status --user A                      - limits, used and state of A in the current window
  reset --user A [--send] [--receive]  - delete A's counter of the current window, one direction or both
  stats                                - the counters of this policyd pod since its start

Flags: --policyd-url (env: YARILO_POLICYD_URL), --policyd-token (env: YARILO_POLICYD_TOKEN),
and the --tls-* flags of the other planes.`)
}

func policydRequest(method, path string, body any) ([]byte, error) {
	return doRequest(policydURL, policydToken, method, path, body)
}

func cmdPolicydStatus(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("policyd status", flag.ContinueOnError)
	user := fs.String("user", "", "mailbox or login")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *user == "" || fs.NArg() > 0 {
		return fmt.Errorf("usage: yarctl policyd status --user A")
	}
	data, err := policydRequest(http.MethodGet, "/api/policyd/status?user="+url.QueryEscape(*user), nil)
	if err != nil {
		return err
	}
	if outputFormat == "json" {
		return printJSON(data, nil)
	}
	return renderPolicydStatus(w, data, policydNow())
}

type policydDirection struct {
	Key     string     `json:"key"`
	Mailbox *int64     `json:"mailbox"`
	Domain  *int64     `json:"domain"`
	Global  int64      `json:"global"`
	Applies string     `json:"applies"`
	Limit   int64      `json:"limit"`
	Used    int64      `json:"used"`
	Left    *int64     `json:"left"`
	State   string     `json:"state"`
	FreeAt  *time.Time `json:"free_at"`
	Error   string     `json:"error"`
}

func renderPolicydStatus(w io.Writer, data []byte, now time.Time) error {
	var st struct {
		User    string           `json:"user"`
		Send    policydDirection `json:"send"`
		Receive policydDirection `json:"receive"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("decode status: %w", err)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "DIRECTION\tMAILBOX\tDOMAIN\tGLOBAL\tAPPLIES\tSTATE\tUSED\tLEFT\tFREE AGAIN")
	dirs := []struct {
		name string
		d    policydDirection
	}{{"send", st.Send}, {"receive", st.Receive}}
	for _, r := range dirs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\t%d\t%s\t%s\n", r.name, optInt(r.d.Mailbox), optInt(r.d.Domain),
			r.d.Global, r.d.Applies, r.d.State, r.d.Used, optInt(r.d.Left), freeAgain(r.d.FreeAt, now))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, r := range dirs {
		if r.d.Error != "" {
			fmt.Fprintf(w, "%s: %s\n", r.name, r.d.Error)
		}
	}
	return nil
}

func optInt(v *int64) string {
	if v == nil {
		return "-"
	}
	return strconv.FormatInt(*v, 10)
}

// freeAgain is the end of the window of a limited direction, with the minutes
// left rounded up.
func freeAgain(at *time.Time, now time.Time) string {
	if at == nil {
		return "-"
	}
	mins := max(int(math.Ceil(at.Sub(now).Minutes())), 0)
	return fmt.Sprintf("%s UTC (in %d min)", at.UTC().Format("15:04"), mins)
}

func cmdPolicydReset(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("policyd reset", flag.ContinueOnError)
	user := fs.String("user", "", "mailbox or login")
	send := fs.Bool("send", false, "reset the send counter")
	receive := fs.Bool("receive", false, "reset the receive counter")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if *user == "" || fs.NArg() > 0 || (!*send && !*receive) {
		return fmt.Errorf("usage: yarctl policyd reset --user A [--send] [--receive] (one direction or both)")
	}
	data, err := policydRequest(http.MethodPost, "/api/policyd/reset",
		map[string]any{"user": *user, "send": *send, "receive": *receive})
	if err != nil {
		return err
	}
	if outputFormat == "json" {
		return printJSON(data, nil)
	}
	var res struct {
		Deleted []struct {
			Direction string `json:"direction"`
			Key       string `json:"key"`
			Existed   bool   `json:"existed"`
		} `json:"deleted"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return fmt.Errorf("decode reset: %w", err)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "DIRECTION\tKEY\tRESULT")
	for _, d := range res.Deleted {
		result := "deleted"
		if !d.Existed {
			result = "no counter in the window"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", d.Direction, d.Key, result)
	}
	return tw.Flush()
}

func cmdPolicydStats(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("policyd stats", flag.ContinueOnError)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: yarctl policyd stats")
	}
	data, err := policydRequest(http.MethodGet, "/api/policyd/stats", nil)
	if err != nil {
		return err
	}
	if outputFormat == "json" {
		return printJSON(data, nil)
	}
	return renderPolicydStats(w, data)
}

func renderPolicydStats(w io.Writer, data []byte) error {
	var st struct {
		Since  time.Time `json:"since"`
		Series map[string][]struct {
			Labels map[string]string `json:"labels"`
			Value  float64           `json:"value"`
		} `json:"series"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("decode stats: %w", err)
	}
	fmt.Fprintf(w, "since %s\n", st.Since.UTC().Format(time.RFC3339))
	type row struct{ series, labels, value string }
	var rows []row
	for name, vals := range st.Series {
		for _, v := range vals {
			keys := make([]string, 0, len(v.Labels))
			for k := range v.Labels {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, len(keys))
			for i, k := range keys {
				parts[i] = k + "=" + v.Labels[k]
			}
			labels := strings.Join(parts, ",")
			if labels == "" {
				labels = "-"
			}
			rows = append(rows, row{name, labels, strconv.FormatFloat(v.Value, 'f', -1, 64)})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].series != rows[j].series {
			return rows[i].series < rows[j].series
		}
		return rows[i].labels < rows[j].labels
	})
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SERIES\tLABELS\tVALUE")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.series, r.labels, r.value)
	}
	return tw.Flush()
}
