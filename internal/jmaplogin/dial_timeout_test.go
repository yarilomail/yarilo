package jmaplogin

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A backend that takes the TCP connection and never answers the TLS
// handshake, as an address a crashed pod left: the connect ends at
// backend_dial_timeout, the request is tried again, and the backend the
// director names next answers it inside the window.
func TestAConnectToADeadBackendEndsAtTheDialTimeout(t *testing.T) {
	live := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("answered"))
	}))
	t.Cleanup(live.Close)
	pool := x509.NewCertPool()
	pool.AddCert(live.Certificate())
	dead := newBlackhole(t, live.Listener.Addr().String())
	dead.kill()

	tm := retryTiming(3 * time.Second)
	tm.BackendDialTimeout = 300 * time.Millisecond
	rt := &seqRouter{addrs: []string{dead.addr(), live.Listener.Addr().String()}}
	_, base := startServer(t, Options{Router: rt, Timing: tm,
		BackendTLS: &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}})
	answered := counterDelta(metricRetries, "", "answered")

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/jmap/api", strings.NewReader(retryBody))
	req.Header.Set("Authorization", basic("u1", "pw"))
	start := time.Now()
	resp, err := (&http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("after %v: %v", time.Since(start).Round(time.Millisecond), err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	took := time.Since(start)
	if resp.StatusCode != http.StatusOK || string(body) != "answered" {
		t.Fatalf("status %d body %q, want the next backend's answer", resp.StatusCode, body)
	}
	if took < tm.BackendDialTimeout || took > 2*time.Second {
		t.Errorf("answered after %v, want just past the %v dial timeout", took, tm.BackendDialTimeout)
	}
	if d := answered(); d != 1 {
		t.Errorf("answered after a retry counted %v, want 1", d)
	}
}
