package jmap

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/yarilomail/yarilo/v2/pkg/fts"
	"github.com/yarilomail/yarilo/v2/pkg/ftsproto"
)

// When the service cannot answer, a filter of header conditions is answered
// from headers under fts_search_read_fallback, as IMAP scans; text and body,
// and every filter without the fallback, are refused as a retry when the
// service is unreachable (#2480).
func TestEmailQueryWhenFTSCannotAnswer(t *testing.T) {
	unreachable := fmt.Errorf("ftsproto: dial: connection refused: %w", ftsproto.ErrUnavailable)
	tests := []struct {
		name      string
		stub      *stubFTS
		fallback  bool
		filter    string
		wantIDs   int
		wantError string
		fallbacks float64
	}{
		{"unreachable, subject that matches", &stubFTS{statusUID: 1, err: unreachable}, true, `{"subject":"probe"}`, 1, "", 1},
		{"unreachable, subject that does not", &stubFTS{statusUID: 1, err: unreachable}, true, `{"subject":"absent"}`, 0, "", 1},
		{"unreachable, from", &stubFTS{statusUID: 1, err: unreachable}, true, `{"from":"alice"}`, 1, "", 1},
		{"unreachable, header present", &stubFTS{statusUID: 1, err: unreachable}, true, `{"header":["Subject"]}`, 1, "", 1},
		{"unreachable, text", &stubFTS{statusUID: 1, err: unreachable}, true, `{"text":"probe"}`, 0, "serverUnavailable", 0},
		{"unreachable, subject without the fallback", &stubFTS{statusUID: 1, err: unreachable}, false, `{"subject":"probe"}`, 0, "serverUnavailable", 0},
		{"engine refusal, subject", &stubFTS{statusUID: 1, err: errors.New("engine down")}, true, `{"subject":"probe"}`, 1, "", 1},
		{"engine refusal, text", &stubFTS{statusUID: 1, err: errors.New("engine down")}, true, `{"text":"probe"}`, 0, "serverFail", 0},
		{"lagging index, subject", &stubFTS{statusUID: 0, byFolder: map[string]fts.Result{}}, true, `{"subject":"probe"}`, 1, "", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := searchServer(t, tc.stub, 4, 64, map[string]string{"INBOX": "body text"})
			s.opts.FTS.ReadFallback = tc.fallback
			req := `{"accountId":"` + testAccount + `","filter":` + tc.filter + `}`
			before := metricValue(t, "search_read_fallback_total", map[string]string{"protocol": "jmap"})
			t.Cleanup(func() {
				if d := metricValue(t, "search_read_fallback_total", map[string]string{"protocol": "jmap"}) - before; d != tc.fallbacks {
					t.Errorf("read fallbacks counted %v, want %v", d, tc.fallbacks)
				}
			})
			if tc.wantError != "" {
				if err := emailQueryError(t, s, req); err["type"] != tc.wantError {
					t.Fatalf("type = %v, want %s", err["type"], tc.wantError)
				}
				return
			}
			got := emailQuery(t, s, req)
			ids, _ := got["ids"].([]any)
			if len(ids) != tc.wantIDs {
				t.Fatalf("ids = %v, want %d", got["ids"], tc.wantIDs)
			}
		})
	}
}

// metricValue reads a counter of the default registry; 0 when it has no such
// series yet.
func metricValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	series:
		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			for k, v := range labels {
				if got[k] != v {
					continue series
				}
			}
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

// A query that stops waiting for the index is counted once, by its reason;
// one the index answers is not counted (#3091).
func TestAJMAPSearchThatGivesUpIsCountedByReason(t *testing.T) {
	down := fmt.Errorf("ftsproto: read: EOF: %w", ftsproto.ErrUnavailable)
	reasons := []string{"add missing unset", "status error", "prepend error", "no progress", "timed out"}
	for _, tc := range []struct {
		name       string
		stub       *stubFTS
		addMissing string
		timeout    time.Duration
		want       string
	}{
		{"behind with no add-missing knob", &stubFTS{}, "", time.Second, "add missing unset"},
		{"the service gone", &stubFTS{statusErr: down}, "priority", time.Second, "status error"},
		{"the queue request refused", &stubFTS{prependErr: down}, "priority", time.Second, "prepend error"},
		{"a running pass that does not move", &stubFTS{}, "priority", 5 * time.Second, "no progress"},
		{"a queued pass to the end of the budget", &stubFTS{queuedFor: 1 << 20}, "priority", 300 * time.Millisecond, "timed out"},
		{"an index that answers", &stubFTS{statusUID: 1}, "priority", time.Second, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.stub.byFolder = map[string]fts.Result{"INBOX": {Definite: []uint32{1}}}
			s := searchServer(t, tc.stub, 4, 8, map[string]string{"INBOX": "needle here"})
			s.opts.FTS.AddMissing, s.opts.FTS.Timeout = tc.addMissing, tc.timeout
			s.opts.FTS.PollInterval, s.opts.FTS.StallTimeout = 5*time.Millisecond, 40*time.Millisecond
			before := map[string]float64{}
			for _, r := range reasons {
				before[r] = metricValue(t, "search_fts_gave_up_total", map[string]string{"protocol": "jmap", "reason": r})
			}
			emailQueryResult(t, s, `{"accountId":"`+testAccount+`","filter":{"text":"needle"}}`)
			for _, r := range reasons {
				want := 0.0
				if r == tc.want {
					want = 1
				}
				if d := metricValue(t, "search_fts_gave_up_total", map[string]string{"protocol": "jmap", "reason": r}) - before[r]; d != want {
					t.Errorf("%s counted %v, want %v", r, d, want)
				}
			}
		})
	}
}

// emailQueryResult runs a query whatever it answers.
func emailQueryResult(t *testing.T, s *Server, args string) {
	t.Helper()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, apiRequest(`{"using":["urn:ietf:params:jmap:mail"],"methodCalls":[
		["Email/query",`+args+`,"c0"]]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body)
	}
}
