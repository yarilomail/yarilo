package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestSearchSeen(t *testing.T) {
	hdr := base64.StdEncoding.EncodeToString([]byte("Subject: smoke search\r\nMessage-ID: <s.1@smoke.test>\r\n\r\n"))
	part := base64.StdEncoding.EncodeToString([]byte("search row"))
	bin := base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 3})
	line := func(folder, uid, h string) string {
		return `{"mailbox":"` + folder + `","uid":` + uid + `,"hdr":"` + h + `","body.1":"` + part + `","binary.2":"` + bin + `"}` + "\n"
	}
	fetch := []string{"* 1 FETCH (UID 4 BODY[1] {10}search row BINARY[2] ~{4}\x00\x01\x02\x03)"}
	for _, tc := range []struct {
		name, body, want string
	}{
		{"the message", line(searchFolder, "4", hdr), ""},
		{"none", "", "0 lines"},
		{"two", line(searchFolder, "4", hdr) + line(searchFolder, "5", hdr), "2 lines"},
		{"an error line", `{"error":"read: gone","mailbox":"x"}` + "\n", "an error"},
		{"another uid", line(searchFolder, "5", hdr), "want UID 4"},
		{"another folder", line("INBOX", "4", hdr), "want UID 4"},
		{"another header", line(searchFolder, "4", base64.StdEncoding.EncodeToString([]byte("Subject: x\r\n\r\n"))), "want UID 4"},
		{"another part", strings.Replace(line(searchFolder, "4", hdr), part, bin, 1), "IMAP FETCH BODY[1]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := searchSeen([]byte(tc.body), "4", "<s.1@smoke.test>", fetch)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("err %v, want %q", err, tc.want)
			}
		})
	}
}

// fakeSearchIMAP is an IMAP server that takes one APPEND, finds it at UID 4,
// and records the verbs it was sent.
func fakeSearchIMAP(t *testing.T) *[]string {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() }) //nolint:errcheck
	var mu sync.Mutex
	verbs := &[]string{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck
				r := bufio.NewReader(conn)
				selected := ""
				fmt.Fprintf(conn, "* OK fake\r\n") //nolint:errcheck
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					tag, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
					verb, _, _ := strings.Cut(rest, " ")
					verb = strings.ToUpper(verb)
					if verb == "UID" {
						verb = "UID " + strings.ToUpper(strings.Fields(rest)[1])
					}
					mu.Lock()
					*verbs = append(*verbs, verb)
					mu.Unlock()
					switch verb {
					case "APPEND":
						var n int
						fmt.Sscanf(rest[strings.LastIndex(rest, "{"):], "{%d}", &n) //nolint:errcheck
						fmt.Fprintf(conn, "+ go\r\n")                               //nolint:errcheck
						buf := make([]byte, n+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						fmt.Fprintf(conn, "%s OK [APPENDUID 7 4] done\r\n", tag) //nolint:errcheck
					case "SELECT":
						selected = strings.Trim(strings.TrimPrefix(rest, "SELECT "), `"`)
						fmt.Fprintf(conn, "* 1 EXISTS\r\n%s OK done\r\n", tag) //nolint:errcheck
					case "UID SEARCH":
						// The expunge row's message, and the copy row's moved
						// one in its source, gone after the row's request.
						if strings.Contains(rest, "<expunge.") || (strings.Contains(rest, "<moved.") && selected == copySource) {
							fmt.Fprintf(conn, "* SEARCH\r\n%s OK done\r\n", tag) //nolint:errcheck
							break
						}
						fmt.Fprintf(conn, "* SEARCH 4\r\n%s OK done\r\n", tag) //nolint:errcheck
					case "UID FETCH":
						if strings.HasSuffix(strings.TrimSpace(rest), "(FLAGS)") {
							fmt.Fprintf(conn, "* 1 FETCH (UID 4 FLAGS (%s))\r\n%s OK done\r\n", flagsKeyword, tag) //nolint:errcheck
							break
						}
						fmt.Fprintf(conn, "* 1 FETCH (UID 4 BODY[1] {10}\r\nsearch row BINARY[2] ~{4}\r\n\x00\x01\x02\x03)\r\n%s OK done\r\n", tag) //nolint:errcheck
					default:
						fmt.Fprintf(conn, "%s OK done\r\n", tag) //nolint:errcheck
					}
				}
			}()
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	for _, f := range []struct {
		p *string
		v string
	}{{flagHost, host}, {flagIMAPHost, ""}, {flagIMAPSPort, port}, {flagIMAPTLS, "none"}} {
		old := *f.p
		*f.p = f.v
		t.Cleanup(func() { *f.p = old })
	}
	return verbs
}

// The row appends, asks message/search by folder and Message-ID, and deletes
// its folder whether the answer passes or not.
func TestCheckMessageSearch(t *testing.T) {
	answer := func(q, folder string) string {
		id := q[strings.Index(q, `"`)+1 : strings.LastIndex(q, `"`)]
		hdr := base64.StdEncoding.EncodeToString([]byte("Message-ID: " + id + "\r\n\r\n"))
		part := base64.StdEncoding.EncodeToString([]byte("search row"))
		bin := base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 3})
		return `{"mailbox":"` + folder + `","uid":4,"hdr":"` + hdr + `","body.1":"` + part + `","binary.2":"` + bin + `"}` + "\n"
	}
	folder := searchFolder
	var asked map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/backend/message/search" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&asked)
		_, _ = io.WriteString(w, answer(fmt.Sprint(asked["query"]), folder))
	}))
	defer api.Close()
	oldAPI, oldDir := *flagBackendAPI, *flagDirectorAPI
	defer func() { *flagBackendAPI, *flagDirectorAPI = oldAPI, oldDir }()
	*flagBackendAPI, *flagDirectorAPI = api.URL, ""

	verbs := fakeSearchIMAP(t)
	if err := checkMessageSearch("u@x", "p"); err != nil {
		t.Fatalf("the row failed against a server that answers it: %v", err)
	}
	if q := fmt.Sprint(asked["query"]); !strings.HasPrefix(q, "MAILBOX "+searchFolder+" HEADER Message-ID \"<search.") || asked["user"] != "u@x" {
		t.Errorf("the row asked %v", asked)
	}
	if got := strings.Join(*verbs, ","); got != "LOGIN,CREATE,APPEND,SELECT,UID SEARCH,UID FETCH,CLOSE,DELETE" {
		t.Errorf("IMAP verbs %s", got)
	}

	folder = "INBOX"
	*verbs = (*verbs)[:0]
	if err := checkMessageSearch("u@x", "p"); err == nil || !strings.Contains(err.Error(), "want UID 4") {
		t.Fatalf("a match in the wrong folder: %v", err)
	}
	if got := strings.Join(*verbs, ","); !strings.HasSuffix(got, "CLOSE,DELETE") {
		t.Errorf("a failing row left its folder: %s", got)
	}
}
