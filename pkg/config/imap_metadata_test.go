package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// protocol.imap.imap_metadata is on and imap_metadata_networks empty by
// default: every client gets METADATA, as before the keys. The list takes
// CIDRs and bare addresses; a value that is neither, and a list with
// imap_metadata false, are refused at load.
func TestIMAPMetadataKeysAreLoaded(t *testing.T) {
	d := Defaults()
	if !d.Protocol.IMAP.IMAPMetadata || len(d.Protocol.IMAP.IMAPMetadataNetworks) != 0 {
		t.Fatalf("defaults: imap_metadata %v, imap_metadata_networks %v", d.Protocol.IMAP.IMAPMetadata, d.Protocol.IMAP.IMAPMetadataNetworks)
	}
	for _, tc := range []struct {
		yaml, want string // want "" accepts
		on         bool
		nets       []string
	}{
		{"imap_metadata: false", "", false, nil},
		{"imap_metadata_networks: [10.1.0.0/16, 192.0.2.7, \"2001:db8::/32\"]", "", true, []string{"10.1.0.0/16", "192.0.2.7", "2001:db8::/32"}},
		{"imap_metadata_networks: [10.1.0.0/33]", `"10.1.0.0/33" is neither a CIDR nor an address`, false, nil},
		{"imap_metadata_networks: [webmail]", `"webmail" is neither a CIDR nor an address`, false, nil},
		{"imap_metadata: false\n    imap_metadata_networks: [10.1.0.0/16]", "names 1 networks while protocol.imap.imap_metadata is false", false, nil},
	} {
		p := filepath.Join(t.TempDir(), "y.yaml")
		if err := os.WriteFile(p, []byte("protocol:\n  imap:\n    "+tc.yaml+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.yaml, err)
		case tc.want == "" && (cfg.Protocol.IMAP.IMAPMetadata != tc.on || !slices.Equal(cfg.Protocol.IMAP.IMAPMetadataNetworks, tc.nets)):
			t.Errorf("%s: loaded %v / %v", tc.yaml, cfg.Protocol.IMAP.IMAPMetadata, cfg.Protocol.IMAP.IMAPMetadataNetworks)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want a refusal saying %q", tc.yaml, err, tc.want)
		}
	}
}

// A bare address is a network of one; a CIDR keeps its length and loses the
// host bits; an IPv4-mapped IPv6 address is the IPv4 one.
func TestParseNetworks(t *testing.T) {
	got, err := ParseNetworks([]string{"192.0.2.7", "10.1.2.3/16", "::ffff:198.51.100.1", "2001:db8::1"})
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{
		netip.MustParsePrefix("192.0.2.7/32"), netip.MustParsePrefix("10.1.0.0/16"),
		netip.MustParsePrefix("198.51.100.1/32"), netip.MustParsePrefix("2001:db8::1/128"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
