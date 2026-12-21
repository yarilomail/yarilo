package config

import (
	"fmt"
	"net/netip"
	"strings"
)

// ParseNetworks reads a list of CIDRs and bare addresses; a bare address is a
// network of one. The first entry that is neither is the error.
func ParseNetworks(list []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(list))
	for _, s := range list {
		s = strings.TrimSpace(s)
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("%q is neither a CIDR nor an address", s)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// checkIMAPMetadata refuses a network list that is not one, and a list that
// would do nothing because METADATA is off for every client.
func checkIMAPMetadata(cfg *Config) error {
	p := cfg.Protocol.IMAP
	if _, err := ParseNetworks(p.IMAPMetadataNetworks); err != nil {
		return fmt.Errorf("config: protocol.imap.imap_metadata_networks: %w", err)
	}
	if !p.IMAPMetadata && len(p.IMAPMetadataNetworks) > 0 {
		return fmt.Errorf("config: protocol.imap.imap_metadata_networks names %d networks while protocol.imap.imap_metadata is false: no client would get METADATA; set imap_metadata to true or empty the list",
			len(p.IMAPMetadataNetworks))
	}
	return nil
}
