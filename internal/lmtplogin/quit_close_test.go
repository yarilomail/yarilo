package lmtplogin

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	ymaster "github.com/yarilomail/yarilo/v2/pkg/authclient"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

// A QUIT through lmtp-login ends with the sender's connection closed at once,
// after a delivery and without one.
func TestQUITThroughLMTPLoginClosesTheConnection(t *testing.T) {
	for _, deliver := range []bool{false, true} {
		name := map[bool]string{false: "no delivery", true: "after a delivery"}[deliver]
		t.Run(name, func(t *testing.T) {
			_, backendAddr := newStubBackend(t)
			proxyAddr := startLMTPLogin(t, testOpts(Options{
				Hostname:          "test.local",
				BackendAddr:       backendAddr,
				AuthMasterAddr:    startTestAuth(t),
				AuthMasterClient:  ymaster.SettingsFrom(config.Defaults().AuthClient),
				WardenAddr:        startTestWarden(t),
				WardenDialTimeout: time.Second,
				ConcurrencyLimit:  5,
			}))
			mta := dialMTA(t, proxyAddr)
			mta.lmtpHandshake(t)
			if deliver {
				mta.mailFrom(t, "sender@example.com")
				mta.rcpt(t, "alice@example.com")
				mta.data(t, "Subject: Test\r\n\r\nHello")
				mta.readDataStatuses(t, 1)
			}
			fmt.Fprintf(mta.conn, "QUIT\r\n")
			mta.readCode(t, 221)
			mta.conn.SetReadDeadline(time.Now().Add(time.Second)) //nolint:errcheck
			if _, err := mta.rd.ReadByte(); !errors.Is(err, io.EOF) {
				t.Fatalf("after QUIT the connection is still open a second later: %v", err)
			}
		})
	}
}
