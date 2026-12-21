package backend

import (
	"context"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/yarilomail/yarilo/v2/internal/auth/protocol"
	"github.com/yarilomail/yarilo/v2/pkg/config"
)

func imapMetadataConfig(t *testing.T, on bool, nets ...string) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	cfg.AuthClient = config.Defaults().AuthClient
	cfg.Storage.MaildirRoot = t.TempDir()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go protocol.NewServer(nil).Serve(ctx, ln)  //nolint:errcheck
	t.Cleanup(func() { cancel(); ln.Close() }) //nolint:errcheck
	cfg.AuthService.Addr = ln.Addr().String()
	cfg.Services.IMAP = &config.ServiceConfig{Enabled: true}
	cfg.Protocol.IMAP.IMAPMetadata, cfg.Protocol.IMAP.IMAPMetadataNetworks = on, nets
	return cfg
}

// protocol.imap.imap_metadata and imap_metadata_networks reach the IMAP
// server; a list the loader would have refused stops the backend instead of
// serving METADATA to every client.
func TestIMAPTakesTheMetadataSettings(t *testing.T) {
	for _, tc := range []struct {
		on   bool
		nets []string
		want []netip.Prefix
	}{
		{true, []string{"10.42.0.0/16", "192.0.2.7"}, []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16"), netip.MustParsePrefix("192.0.2.7/32")}},
		{false, nil, []netip.Prefix{}},
	} {
		s, err := New(imapMetadataConfig(t, tc.on, tc.nets...))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		opts := reflect.ValueOf(s.imap).Elem().FieldByName("opts")
		if got := opts.FieldByName("MetadataOffForClients").Bool(); got != !tc.on {
			t.Errorf("imap_metadata %v: MetadataOffForClients = %v", tc.on, got)
		}
		if got := opts.FieldByName("MetadataNetworks").Len(); got != len(tc.want) {
			t.Errorf("imap_metadata_networks %v: %d networks reach the server, want %d", tc.nets, got, len(tc.want))
		}
		if got, err := imapMetadataNetworks(imapMetadataConfig(t, tc.on, tc.nets...)); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("imap_metadata_networks %v: %v, %v, want %v", tc.nets, got, err, tc.want)
		}
	}
	if _, err := New(imapMetadataConfig(t, true, "webmail")); err == nil || !strings.Contains(err.Error(), "imap_metadata_networks") {
		t.Fatalf("a list that is not one: %v", err)
	}
}
