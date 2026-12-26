package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRenderPolicydStatus(t *testing.T) {
	now := time.Date(2026, 12, 24, 14, 52, 30, 0, time.UTC)
	for _, tc := range []struct {
		name string
		body string
		want []string
	}{
		{"domain limit and a limited receive", `{"user":"alice@example.com",
			"send":{"key":"alice@example.com","mailbox":null,"domain":300,"global":300,"applies":"domain","limit":300,"used":212,"left":88,"state":"ok","free_at":null},
			"receive":{"key":"alice@example.com","mailbox":null,"domain":null,"global":1000,"applies":"global","limit":1000,"used":1000,"left":0,"state":"limited","free_at":"2026-12-24T15:00:00Z"}}`,
			[]string{
				"DIRECTION  MAILBOX  DOMAIN  GLOBAL  APPLIES  STATE    USED  LEFT  FREE AGAIN",
				"send       -        300     300     domain   ok       212   88    -",
				"receive    -        -       1000    global   limited  1000  0     15:00 UTC (in 8 min)",
			}},
		{"exempt mailbox and an unknown alias answer", `{"user":"bob@example.com",
			"send":{"key":"bob@example.com","mailbox":0,"domain":null,"global":300,"applies":"mailbox","limit":0,"used":5,"left":null,"state":"exempt","free_at":null},
			"receive":{"key":"","mailbox":null,"domain":null,"global":1000,"applies":"global","limit":1000,"used":0,"left":null,"state":"unknown","free_at":null,"error":"alias query: timeout"}}`,
			[]string{
				"send       0        -       300     mailbox  exempt   5     -     -",
				"receive    -        -       1000    global   unknown  0     -     -",
				"receive: alias query: timeout",
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := renderPolicydStatus(&buf, []byte(tc.body), now); err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
			for _, w := range tc.want {
				found := false
				for _, g := range got {
					if strings.TrimRight(g, " ") == w {
						found = true
					}
				}
				if !found {
					t.Errorf("no line %q in\n%s", w, buf.String())
				}
			}
		})
	}
}

func TestRenderPolicydStats(t *testing.T) {
	body := `{"since":"2026-12-24T10:00:00Z","series":{
		"requests_total":[{"labels":{"state":"RCPT","direction":"send","result":"dunno"},"value":12},{"labels":{"direction":"receive","result":"reject","state":"RCPT"},"value":2}],
		"conn_open":[{"value":3}],
		"backend_errors_total":[{"labels":{"backend":"sql"},"value":1}]}}`
	var buf bytes.Buffer
	if err := renderPolicydStats(&buf, []byte(body)); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		lines = append(lines, strings.Join(strings.Fields(l), " "))
	}
	want := []string{
		"since 2026-12-24T10:00:00Z",
		"SERIES LABELS VALUE",
		"backend_errors_total backend=sql 1",
		"conn_open - 3",
		"requests_total direction=receive,result=reject,state=RCPT 2",
		"requests_total direction=send,result=dunno,state=RCPT 12",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// policydServer records the one request a command sends and answers it.
func policydServer(t *testing.T, answer string) *http.Request {
	t.Helper()
	got := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*got = *r.Clone(r.Context())
		got.Body = io.NopCloser(bytes.NewReader(body))
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("YARILO_ADMIN_TYPE", "policyd")
	t.Setenv("YARILO_API_URL", srv.URL)
	t.Setenv("YARILO_API_TOKEN", "tok")
	url, token, format := policydURL, policydToken, outputFormat
	t.Cleanup(func() { policydURL, policydToken, outputFormat = url, token, format })
	policydURL, policydToken, outputFormat = "http://127.0.0.1:1", "", "human"
	applyPlaneEnv()
	return got
}

func TestPolicydCommandsSendTheirRequest(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		answer     string
		wantMethod string
		wantPath   string
		wantBody   map[string]any
	}{
		{"status", []string{"status", "--user", "a+x@example.com"}, `{"send":{},"receive":{}}`,
			http.MethodGet, "/api/policyd/status?user=a%2Bx%40example.com", nil},
		{"reset send", []string{"reset", "--user", "a@example.com", "--send"}, `{"deleted":[]}`,
			http.MethodPost, "/api/policyd/reset", map[string]any{"user": "a@example.com", "send": true, "receive": false}},
		{"reset both", []string{"policyd", "reset", "--user", "a@example.com", "--send", "--receive"}, `{"deleted":[]}`,
			http.MethodPost, "/api/policyd/reset", map[string]any{"user": "a@example.com", "send": true, "receive": true}},
		{"stats", []string{"stats"}, `{"since":"2026-12-24T10:00:00Z","series":{}}`,
			http.MethodGet, "/api/policyd/stats", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := policydServer(t, tc.answer)
			if err := dispatch(tc.args); err != nil {
				t.Fatal(err)
			}
			if got.Method != tc.wantMethod || got.URL.RequestURI() != tc.wantPath {
				t.Fatalf("request %s %s, want %s %s", got.Method, got.URL.RequestURI(), tc.wantMethod, tc.wantPath)
			}
			if a := got.Header.Get("Authorization"); a != "Bearer tok" {
				t.Fatalf("Authorization %q, want the token of YARILO_API_TOKEN", a)
			}
			if tc.wantBody != nil {
				var body map[string]any
				if err := json.NewDecoder(got.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				for k, v := range tc.wantBody {
					if body[k] != v {
						t.Errorf("body %s = %v, want %v", k, body[k], v)
					}
				}
			}
		})
	}
}

func TestPolicydRefusesBeforeARequest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		adminType string
		args      []string
		want      string
	}{
		{"reset without a direction", "", []string{"reset", "--user", "a@example.com"}, "one direction or both"},
		{"reset without a user", "", []string{"reset", "--send"}, "usage: yarctl policyd reset"},
		{"status without a user", "", []string{"status"}, "usage: yarctl policyd status"},
		{"another plane", "", []string{"backend", "quota", "show"}, "addresses a different one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := policydServer(t, `{}`)
			if tc.adminType != "" {
				t.Setenv("YARILO_ADMIN_TYPE", tc.adminType)
			}
			if err := dispatch(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one that says %q", err, tc.want)
			}
			if got.Method != "" {
				t.Fatalf("a request was sent: %s %s", got.Method, got.URL)
			}
		})
	}
}

// In the backend-api container, the one with the admin certificate, the
// policyd plane takes its own URL and token, not the backend's.
func TestPolicydFromABackendContainer(t *testing.T) {
	got := policydServer(t, `{"since":"2026-12-24T10:00:00Z","series":{}}`)
	policyd := policydURL
	t.Setenv("YARILO_ADMIN_TYPE", "backend")
	t.Setenv("YARILO_API_URL", "http://127.0.0.1:1")
	t.Setenv("YARILO_API_TOKEN", "backend-tok")
	policydURL, policydToken = policyd, "policyd-tok"
	applyPlaneEnv()
	if err := dispatch([]string{"policyd", "stats"}); err != nil {
		t.Fatal(err)
	}
	if got.URL == nil || got.URL.Path != "/api/policyd/stats" {
		t.Fatalf("no request reached policyd: %v", got.URL)
	}
	if a := got.Header.Get("Authorization"); a != "Bearer policyd-tok" {
		t.Fatalf("Authorization %q, want the policyd token", a)
	}
}

// The reset table says per direction whether a counter of the window was there.
func TestPolicydResetSaysWhatItDeleted(t *testing.T) {
	policydServer(t, `{"deleted":[{"direction":"send","key":"p:send:a@example.com","existed":true},`+
		`{"direction":"receive","key":"p:receive:a@example.com","existed":false}]}`)
	var out strings.Builder
	if err := cmdPolicydReset(&out, []string{"--user", "a@example.com", "--send", "--receive"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"send       p:send:a@example.com     deleted", "receive    p:receive:a@example.com  no counter in the window"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
