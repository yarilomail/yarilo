package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/mtls"
	"github.com/yarilomail/yarilo/v2/pkg/mtls/mtlstest"
	"github.com/yarilomail/yarilo/v2/pkg/sockaddr"
)

// yarctl auth cache flush reaches a master listener under internal mTLS: the
// internal certificate names the service, not the address dialled, so the
// handshake needs --tls-server-name. Before, no ServerName was set and every
// auth command failed against mTLS (docs-internal#373).
func TestAuthCacheFlushOverMTLS(t *testing.T) {
	ca := mtlstest.NewCA(t)
	srvCert, srvKey := ca.Role(t, mtls.RoleAuth)
	srvTLS, err := mtls.ServerConfig(srvCert, srvKey, ca.CAFile, mtls.ListenerAuthMaster)
	if err != nil {
		t.Fatal(err)
	}
	cache := protocol.NewCache(1<<20, time.Hour, 0)
	cache.Insert("imap\talice@example.com", "alice@example.com", "pw", protocol.ResultOK, nil)
	srv := protocol.NewMasterServer(nil, protocol.WithMasterCache(cache))
	ln, err := srv.Listen("127.0.0.1:0", sockaddr.Perm{}, srvTLS)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Serve(ctx, ln) //nolint:errcheck

	cliCert, cliKey := ca.Role(t, mtls.RoleAdmin)
	old := [5]string{authAddr, authCert, authKey, authCA, tlsServerName}
	t.Cleanup(func() { authAddr, authCert, authKey, authCA, tlsServerName = old[0], old[1], old[2], old[3], old[4] })
	authAddr, authCert, authKey, authCA = ln.Addr().String(), cliCert, cliKey, ca.CAFile

	tlsServerName = ""
	if _, err := yarctl(t, "auth", "cache", "flush", "alice@example.com"); err == nil || !strings.Contains(err.Error(), "--tls-server-name") {
		t.Errorf("without a server name: %v, want an error naming --tls-server-name", err)
	}

	tlsServerName = mtlstest.ServerName
	out, err := yarctl(t, "auth", "cache", "flush", "alice@example.com")
	if err != nil {
		t.Fatalf("flush over mTLS: %v", err)
	}
	if !strings.Contains(out, "1 cache entries flushed") {
		t.Errorf("output %q, want one entry flushed", out)
	}
}
